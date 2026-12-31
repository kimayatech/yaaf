// Unit tests for how a sandbox's Git is set up. The checkout itself is tested in e2e.
import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { gitEnv, repairHead } from "../../worker-sdk/dist/repositories.js";

const git = (dir, env, ...args) => execFileSync("git", args, { cwd: dir, encoding: "utf8", env: { ...process.env, ...env }, stdio: ["ignore", "pipe", "pipe"] }).trim();

test("only the run's repositories go to the proxy", () => {
  const env = gitEnv({ url: "http://proxy/git/", token: "t", repositories: [{ url: "https://github.com/acme/shop", path: "shop" }, { url: "https://github.com/acme/shop-api.git", path: "api" }] });
  const goesTo = (url) => git(os.tmpdir(), env, "ls-remote", "--get-url", url);
  for (const [from, to] of Object.entries({
    "https://github.com/acme/shop": "http://proxy/git/github.com/acme/shop",
    "https://github.com/acme/shop.git": "http://proxy/git/github.com/acme/shop.git",
    "https://github.com/acme/shop/": "http://proxy/git/github.com/acme/shop/",
    "git@github.com:acme/shop.git": "http://proxy/git/github.com/acme/shop.git",
    "https://github.com/acme/shop-api": "http://proxy/git/github.com/acme/shop-api",
  })) {
    assert.equal(goesTo(from), to);
  }
  for (const other of ["shop-tools", "shop_x", "shop.js", "shop.github.io", "shop-api-docs.git", "other"]) {
    assert.equal(goesTo(`https://github.com/acme/${other}`), `https://github.com/acme/${other}`);
  }
});

test("a repository whose last commit is missing goes back to the one before", async () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "yaaf-repair-"));
  const me = { GIT_AUTHOR_NAME: "a", GIT_AUTHOR_EMAIL: "a@example.com", GIT_COMMITTER_NAME: "a", GIT_COMMITTER_EMAIL: "a@example.com" };
  const warnings = [];
  const repair = () => repairHead(dir, { url: "https://github.com/acme/shop", path: "shop" }, { emit: (type, p) => warnings.push(`${type} ${p.reason}`) });
  try {
    git(dir, me, "init", "-q", "-b", "main");
    await repair(); // no commits yet
    const commit = (text) => {
      fs.writeFileSync(path.join(dir, "a.txt"), text);
      git(dir, me, "add", ".");
      git(dir, me, "commit", "-qm", text);
      return git(dir, me, "rev-parse", "HEAD");
    };
    const first = commit("one");
    const second = commit("two");
    await repair();
    assert.deepEqual(warnings, []);
    fs.rmSync(path.join(dir, ".git", "objects", second.slice(0, 2), second.slice(2)));
    await repair();
    assert.equal(warnings.length, 1);
    assert.match(warnings[0], /^policy\.warning The last commit in shop was lost/);
    assert.equal(git(dir, me, "rev-parse", "main"), first);
    assert.equal(git(dir, me, "status", "--short"), "M a.txt");
    assert.equal(fs.readFileSync(path.join(dir, "a.txt"), "utf8"), "two");
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});
