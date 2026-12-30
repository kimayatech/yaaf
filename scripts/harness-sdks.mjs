// Moves the workers to newer releases of the model makers' own SDKs.
//
//   node scripts/harness-sdks.mjs check                   what is behind, as JSON
//   node scripts/harness-sdks.mjs update claude           to the newest release
//   node scripts/harness-sdks.mjs update claude 0.3.400   to this one
//
// The ids are claude, openai, pi and antigravity. `update` changes the manifests and the
// lockfile only. It installs nothing and runs no code from the packages.
import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const root = process.env.YAAF_SDKS_ROOT || path.join(path.dirname(fileURLToPath(import.meta.url)), "..");

// The first package decides whether an SDK is behind. `along` ones move with it.
export const sdks = {
  claude: { name: "Claude Agent SDK", worker: "worker-claude", packages: ["@anthropic-ai/claude-agent-sdk"], along: ["@anthropic-ai/sdk"] },
  openai: { name: "OpenAI Agents SDK", worker: "worker-openai", packages: ["@openai/agents"], along: ["openai"] },
  // Pi's two packages are released together, under one version.
  pi: { name: "Pi", worker: "worker-pi", packages: ["@earendil-works/pi-ai", "@earendil-works/pi-agent-core"], along: [] },
  antigravity: { name: "Google Antigravity SDK", worker: "worker-antigravity", python: "google-antigravity" },
};

const exactVersion = /^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$/;
const read = (file) => readFileSync(path.join(root, file), "utf8");
const write = (file, text) => writeFileSync(path.join(root, file), text);
const requirements = (sdk) => `workers/${sdk.worker}/requirements.txt`;

async function json(url) {
  const res = await fetch(url, { signal: AbortSignal.timeout(30_000) });
  if (!res.ok) throw new Error(`${url}: HTTP ${res.status}`);
  return res.json();
}

/** The newest stable release of a package. */
async function newest(name, python) {
  const version = python
    ? (await json(`https://pypi.org/pypi/${name}/json`)).info.version
    : (await json(`https://registry.npmjs.org/${name.replace("/", "%2f")}/latest`)).version;
  if (!exactVersion.test(version)) throw new Error(`${name}: unexpected version ${JSON.stringify(version)}`);
  return version;
}

export function installed(sdk) {
  if (sdk.python) {
    const m = read(requirements(sdk)).match(new RegExp(`^${sdk.python}==(\\S+)$`, "m"));
    if (!m) throw new Error(`${requirements(sdk)} doesn't pin ${sdk.python}`);
    return m[1];
  }
  const { packages } = JSON.parse(read("package-lock.json"));
  const at = packages[`workers/${sdk.worker}/node_modules/${sdk.packages[0]}`] ?? packages[`node_modules/${sdk.packages[0]}`];
  return at.version;
}

/** Whether version a comes before b. A prerelease comes before its release. */
export function isOlder(a, b) {
  const parts = (v) => v.split("-")[0].split(".").map(Number);
  const [x, y] = [parts(a), parts(b)];
  for (let i = 0; i < 3; i++) if (x[i] !== y[i]) return x[i] < y[i];
  return a.includes("-") && !b.includes("-");
}

export async function check() {
  const behind = [];
  for (const [id, sdk] of Object.entries(sdks)) {
    const from = installed(sdk);
    const to = await newest(sdk.python ?? sdk.packages[0], sdk.python);
    if (isOlder(from, to)) behind.push({ id, name: sdk.name, package: sdk.python ?? sdk.packages[0], from, to });
  }
  return behind;
}

export async function update(id, version) {
  const sdk = Object.hasOwn(sdks, id) ? sdks[id] : undefined;
  if (!sdk) throw new Error(`unknown SDK ${JSON.stringify(id)}: use one of ${Object.keys(sdks).join(", ")}`);
  if (version !== undefined && !exactVersion.test(version)) throw new Error(`${JSON.stringify(version)} is not a version`);
  version ??= await newest(sdk.python ?? sdk.packages[0], sdk.python);
  const from = installed(sdk);

  if (sdk.python) {
    write(requirements(sdk), read(requirements(sdk)).replace(`${sdk.python}==${from}`, `${sdk.python}==${version}`));
    const project = `workers/${sdk.worker}/pyproject.toml`;
    write(project, read(project).replace(new RegExp(`(${sdk.python}>=)[^"]+`), `$1${version}`));
    return { from, to: version };
  }
  const file = `workers/${sdk.worker}/package.json`;
  const manifest = JSON.parse(read(file));
  const versions = {};
  for (const name of sdk.packages) versions[name] = version;
  for (const name of sdk.along) versions[name] = await newest(name);
  // How far npm may move on its own: ~ or ^.
  const ranges = Object.fromEntries(Object.keys(versions).map((name) => [name, manifest.dependencies[name].match(/^[~^]?/)[0]]));
  const lock = (range) => {
    for (const [name, v] of Object.entries(versions)) manifest.dependencies[name] = range(name) + v;
    write(file, JSON.stringify(manifest, null, 2) + "\n");
    // Without package names, which would make npm write ranges of its own.
    execFileSync("npm", ["install", "--package-lock-only", "--ignore-scripts", "--no-audit", "--no-fund"], {
      cwd: root,
      stdio: ["ignore", 2, 2],
    });
  };
  // Lock exactly these versions first, or npm would go on to the newest in the range.
  lock(() => "");
  lock((name) => ranges[name]);
  const to = installed(sdk);
  if (to !== version) throw new Error(`the lockfile has ${sdk.packages[0]} ${to}, not ${version}`);
  return { from, to };
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  const [command, ...args] = process.argv.slice(2);
  try {
    if (command === "check" && args.length === 0) console.log(JSON.stringify(await check()));
    else if (command === "update" && (args.length === 1 || args.length === 2)) console.log(JSON.stringify(await update(...args)));
    else throw new Error("usage: harness-sdks.mjs check | update <claude|openai|pi|antigravity> [version]");
  } catch (err) {
    console.error(err.message);
    process.exitCode = 1;
  }
}
