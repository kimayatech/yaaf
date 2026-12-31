import { execFile } from "node:child_process";
import * as fs from "node:fs";
import * as path from "node:path";
import type { StartRunCommand, WorkerEmitter } from "./index.js";

export interface Repository {
  url: string;
  branch?: string;
  depth?: number;
  path: string;
  push?: string[];
}

/** What a run with Git repositories needs. See GitSetup in protocol/protocol.go. */
export interface GitSetup {
  url: string;
  token: string;
  repositories: Repository[];
  name?: string;
  email?: string;
}

const tries = 3;
/** Names folders of a checkout in progress, in the workspace. */
const checkoutPrefix = ".yaaf-checkout-";
/**
 * Is in a repository's .git folder and lists the repository's symbolic links. yaaf doesn't
 * copy links between a sandbox and the agent plane, and Git would take them for deleted.
 */
const linksFile = "yaaf-links";
const maxLinks = 100_000;

/**
 * Puts the run's repositories in the workspace where they aren't there yet, and has Git
 * reach them through yaaf's proxy. Call what it returns when the agent is done.
 */
export async function checkOutRepositories(cmd: StartRunCommand, emitter: WorkerEmitter): Promise<() => void> {
  const git = cmd.git;
  if (!git?.repositories.length) return () => {};
  await checkGit();
  Object.assign(process.env, gitEnv(git, process.env.GIT_CONFIG_COUNT));
  for (const name of fs.readdirSync(cmd.workspaceDir)) {
    if (name.startsWith(checkoutPrefix)) fs.rmSync(path.join(cmd.workspaceDir, name), { recursive: true, force: true });
  }
  for (const repo of git.repositories) {
    const dir = path.join(cmd.workspaceDir, repo.path);
    if (hasFiles(dir)) {
      if (!isFolder(path.join(dir, ".git"))) {
        emitter.emit("policy.warning", {
          toolName: "git",
          action: "warn",
          reason: `${repo.url} wasn't checked out, because the thread has a folder ${repo.path} with other files.`,
        });
        continue;
      }
      unlock(path.join(dir, ".git"));
      restoreLinks(dir);
      await repairHead(dir, repo, emitter);
      continue;
    }
    try {
      await clone(cmd.workspaceDir, repo, dir, emitter);
    } catch (err) {
      throw new Error(`could not check out ${repo.url}: ${err instanceof Error ? err.message : err}`);
    }
  }
  const save = () => {
    for (const repo of git.repositories) saveLinks(path.join(cmd.workspaceDir, repo.path));
  };
  // Also meanwhile, for the case that this sandbox is lost.
  const timer = setInterval(save, ((cmd.checkpointSec ?? 120) * 1000) / 2);
  timer.unref();
  return () => {
    clearInterval(timer);
    save();
  };
}

function run(args: string[], env?: NodeJS.ProcessEnv): Promise<{ ok: boolean; out: string; missing?: boolean }> {
  return new Promise((resolve) => {
    execFile("git", args, { maxBuffer: 16 << 20, env: env ?? process.env }, (err, stdout, stderr) => {
      resolve({ ok: !err, out: stdout + stderr || (err?.message ?? ""), missing: (err as NodeJS.ErrnoException | null)?.code === "ENOENT" });
    });
  });
}

/**
 * Runs a command of yaaf's own in a repository that is there already. Its settings can name
 * programs that Git starts, and none of them may run here: not a file system monitor, a hook,
 * or a remote that has a missing commit. Filters would run in commands that look at the content
 * of files, so none of those is used.
 */
function runIn(dir: string, args: string[]) {
  return run(["--no-pager", "-C", dir, "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", ...args], {
    ...process.env,
    GIT_ALLOW_PROTOCOL: "none", // also for a Git that doesn't know the next one
    GIT_NO_LAZY_FETCH: "1",
  });
}

async function checkGit(): Promise<void> {
  const { ok, out, missing } = await run(["version"]);
  if (missing) throw new Error("the agent has repositories, and its sandbox's image has no git");
  const version = /git version (\d+)\.(\d+)/.exec(out);
  // Older ones can't be told of the proxy through the environment.
  if (ok && version && (Number(version[1]) < 2 || (Number(version[1]) === 2 && Number(version[2]) < 31))) {
    throw new Error(`the agent has repositories, which need git 2.31 or later. Its sandbox's image has ${version[1]}.${version[2]}`);
  }
}

/**
 * A checkpoint that was taken during a commit can have the branch without the commit. If the
 * sandbox was lost right then, this goes back to the last commit that is there. The files stay.
 */
export async function repairHead(dir: string, repo: Repository, emitter: WorkerEmitter): Promise<void> {
  const there = async (id: string) => (await runIn(dir, ["cat-file", "-e", `${id}^{commit}`])).ok;
  const head = await runIn(dir, ["rev-parse", "--verify", "--quiet", "HEAD"]);
  if (!head.ok || (await there("HEAD"))) return; // without commits, it isn't ok
  let log: string[] = [];
  try {
    log = fs.readFileSync(path.join(dir, ".git", "logs", "HEAD"), "utf8").split("\n").reverse();
  } catch {
    // then there is nothing to go back to
  }
  let good = "";
  for (const id of log.flatMap((l) => l.split(" ", 2).reverse())) {
    if (/^[0-9a-f]{40,64}$/.test(id) && !/^0+$/.test(id) && (await there(id))) {
      good = id;
      break;
    }
  }
  const repaired = good !== "" && (await runIn(dir, ["update-ref", "HEAD", good])).ok && (await runIn(dir, ["read-tree", "HEAD"])).ok;
  emitter.emit("policy.warning", {
    toolName: "git",
    action: "warn",
    reason: repaired
      ? `The last commit in ${repo.path} was lost with its sandbox. The repository is back at ${good.slice(0, 7)}, and the files are as they were.`
      : `The last commit in ${repo.path} was lost with its sandbox, and the repository can't be repaired. Clone it again.`,
  });
}

async function clone(workspace: string, repo: Repository, dir: string, emitter: WorkerEmitter): Promise<void> {
  const began = Date.now();
  const tmp = fs.mkdtempSync(path.join(workspace, checkoutPrefix));
  try {
    const to = path.join(tmp, "r");
    const args = ["clone", "--quiet"];
    if (repo.branch) args.push("--branch", repo.branch);
    if (repo.depth) args.push("--depth", String(repo.depth));
    args.push("--", repo.url, to);
    for (let n = 1; ; n++) {
      const { ok, out } = await run(args);
      if (ok) break;
      const text = gitError(out);
      if (n === tries || !worthAnotherTry(text)) throw new Error(text);
      fs.rmSync(to, { recursive: true, force: true });
      await new Promise((r) => setTimeout(r, n * 2000));
    }
    fs.mkdirSync(path.dirname(dir), { recursive: true });
    fs.rmSync(dir, { recursive: true, force: true }); // empty, if it is there
    fs.renameSync(to, dir);
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
  // Both fail in a repository without commits.
  const commit = await runIn(dir, ["rev-parse", "--verify", "--quiet", "HEAD"]);
  const branch = await runIn(dir, ["symbolic-ref", "--short", "--quiet", "HEAD"]);
  emitter.emit("repository.checked_out", {
    repository: repo.url,
    path: repo.path,
    branch: branch.ok ? branch.out.trim() : "",
    commit: commit.ok ? commit.out.trim() : "",
    durationMs: Date.now() - began,
  });
}

/**
 * Settings that send Git to the proxy for the run's repositories, whatever form of their
 * address it is given. They are in the environment, so that nothing of them stays in the
 * workspace. have is the number of settings that are there already.
 */
export function gitEnv(git: GitSetup, have?: string): Record<string, string> {
  let n = Number.parseInt(have ?? "", 10) || 0;
  const env: Record<string, string> = { GIT_TERMINAL_PROMPT: "0" };
  const set = (key: string, value: string) => {
    env[`GIT_CONFIG_KEY_${n}`] = key;
    env[`GIT_CONFIG_VALUE_${n}`] = value;
    env.GIT_CONFIG_COUNT = String(++n);
  };
  set(`http.${git.url}.extraHeader`, `Authorization: Bearer ${git.token}`);
  for (const repo of git.repositories) {
    const [, scheme, host, name] = /^(https?):\/\/([^/]+)\/(.+?)(?:\.git)?$/.exec(repo.url) ?? [];
    if (!name) continue;
    const key = `url.${git.url}${host}/${name}.insteadOf`;
    const address = `${scheme}://${host}/${name}`;
    set(key, address);
    // Git compares only the begin of an address, and the longest match wins. So this leaves
    // shop-api and shop.github.io alone when the run has shop. It would take too many settings
    // to do so for every name, such as shop2.
    for (const other of ["-", "_", ".", ".gith"]) set(`url.${address}${other}.insteadOf`, address + other);
    set(`${key.replace(/\.insteadOf$/, "")}.git.insteadOf`, `${address}.git`);
    if (!host.includes(":")) {
      set(key, `git@${host}:${name}`);
      set(key, `ssh://git@${host}/${name}`);
    }
  }
  set("credential.helper", "");
  set("safe.directory", "*"); // the files can belong to the agent plane's user
  set("user.name", git.name || "yaaf agent");
  set("user.email", git.email || "agent@yaaf.invalid");
  set("push.autoSetupRemote", "true");
  set("gc.autoDetach", "false"); // it would go on after the turn
  return env;
}

/** What went wrong: yaaf's own words if the proxy refused, else the last lines of Git's. */
function gitError(out: string): string {
  const lines = out
    .split("\n")
    .map((l) => l.replace(/^remote: /, "").trim())
    .filter((l) => l && !l.startsWith("Cloning into") && !l.startsWith("Command failed"));
  const own = lines.filter((l) => l.startsWith("yaaf: "));
  if (own.length) return own.join("\n");
  return lines.slice(-10).join("\n") || "git failed";
}

function worthAnotherTry(text: string): boolean {
  return !["yaaf: no access", "answered 4", "isn't one of this agent's", "to another host", "not found in upstream", "No space left"].some((s) => text.includes(s));
}

function hasFiles(dir: string): boolean {
  try {
    return fs.readdirSync(dir).length > 0;
  } catch {
    return fs.existsSync(dir);
  }
}

function isFolder(dir: string): boolean {
  return fs.lstatSync(dir, { throwIfNoEntry: false })?.isDirectory() ?? false;
}

/** Removes what Git leaves when its sandbox is lost in a command. No other one runs now. */
function unlock(gitDir: string): void {
  const walk = (dir: string, deep: boolean) => {
    let entries: fs.Dirent[] = [];
    try {
      entries = fs.readdirSync(dir, { withFileTypes: true });
    } catch {
      return; // packed-refs may be all there is
    }
    for (const e of entries) {
      const at = path.join(dir, e.name);
      if (e.isDirectory() && deep) walk(at, true);
      else if (e.isFile() && e.name.endsWith(".lock")) fs.rmSync(at, { force: true });
    }
  };
  walk(gitDir, false);
  walk(path.join(gitDir, "refs"), true);
}

export function saveLinks(dir: string): void {
  const gitDir = path.join(dir, ".git");
  if (!isFolder(gitDir)) return;
  const links: Record<string, string> = {};
  let n = 0;
  const walk = (rel: string) => {
    let entries: fs.Dirent[] = [];
    try {
      entries = fs.readdirSync(path.join(dir, rel), { withFileTypes: true });
    } catch {
      return; // deleted meanwhile
    }
    for (const e of entries) {
      const name = path.join(rel, e.name);
      if (e.isDirectory()) {
        if (name !== ".git") walk(name);
      } else if (e.isSymbolicLink() && n < maxLinks) {
        try {
          links[name] = fs.readlinkSync(path.join(dir, name));
          n++;
        } catch {
          // deleted meanwhile
        }
      }
    }
  };
  walk("");
  const file = path.join(gitDir, linksFile);
  const text = JSON.stringify(links);
  try {
    const old = fs.existsSync(file) ? fs.readFileSync(file, "utf8") : "{}";
    if (old !== text) fs.writeFileSync(file, text);
  } catch (err) {
    console.error(`yaaf: could not remember the links in ${dir}: ${err}`);
  }
}

export function restoreLinks(dir: string): void {
  let links: Record<string, string>;
  try {
    links = JSON.parse(fs.readFileSync(path.join(dir, ".git", linksFile), "utf8"));
  } catch {
    return; // it has none
  }
  for (const [name, to] of Object.entries(links ?? {})) {
    if (path.isAbsolute(name) || name.split(path.sep).includes("..") || typeof to !== "string") continue;
    try {
      // Folders are copied, so a missing one was deleted.
      if (!fs.lstatSync(path.join(dir, name), { throwIfNoEntry: false })) fs.symlinkSync(to, path.join(dir, name));
    } catch {
      // the folder is gone
    }
  }
}
