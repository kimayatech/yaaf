// Sets yaaf up for this app, through the same API you can call from your own scripts:
// a secret, a tool server that uses it, an agent with that tool server, and a rule that makes
// refunds wait for the customer. Safe to run again: it updates what it made.
//
//   npm run setup                                   a local yaaf at http://127.0.0.1:8080
//   YAAF_URL=... YAAF_API_KEY=... TOOLS_URL=https://your-app.example.com/mcp npm run setup
import { randomBytes } from "node:crypto";
import { existsSync, readFileSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { parseEnv } from "node:util";
import { agentSpec } from "./agent.mjs";

const envFile = join(dirname(fileURLToPath(import.meta.url)), ".env");

const YAAF_URL = (process.env.YAAF_URL ?? "http://127.0.0.1:8080").replace(/\/+$/, "");
// Where yaaf reaches this app's tool server. yaaf Cloud needs a public https address.
const TOOLS_URL = process.env.TOOLS_URL ?? `http://127.0.0.1:${process.env.PORT ?? 3003}/mcp`;

async function api(method, path, body) {
  const res = await fetch(YAAF_URL + path, {
    method,
    headers: {
      "Content-Type": "application/json",
      ...(process.env.YAAF_API_KEY ? { "X-Yaaf-API-Key": process.env.YAAF_API_KEY } : {}),
    },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const text = await res.text();
  if (!res.ok) throw Object.assign(new Error(`${method} ${path}: ${res.status} ${text}`), { status: res.status });
  return text ? JSON.parse(text) : undefined;
}

function stop(message) {
  console.error(message);
  process.exit(1);
}

// What an earlier run made is in .env: the secret and the ids. Anything else with the same
// name is someone else's, and this script leaves it alone.
const saved = existsSync(envFile) ? parseEnv(readFileSync(envFile, "utf8")) : {};
function save(values) {
  Object.assign(saved, values);
  const lines = Object.entries(saved).map(([name, value]) => `${name}=${value}\n`);
  writeFileSync(envFile, lines.join(""), { mode: 0o600 });
}

// 1. A harness that has a model key, before anything is made. The demo harness answers with
// scripted text and calls no tools.
const { harnesses } = await api("GET", "/v1/models");
const ready = harnesses.find((h) => h.harness === process.env.YAAF_HARNESS) ?? harnesses.find((h) => h.ready && !h.keyless && h.harness !== "demo");
if (!ready) stop("No model key is set up. Add one in Studio under Integrations, Model providers, then run this again.");

const { servers } = await api("GET", "/v1/mcp-servers");
const mine = servers.find((s) => s.id === saved.ORDERS_SERVER_ID);
if (!mine && servers.some((s) => s.name === "orders")) {
  stop("This workspace already has a tool server named `orders` that this script didn't make. Rename or remove it in Studio under Integrations, then run this again.");
}
if (!saved.ORDERS_TOOLS_SECRET) {
  const { secrets } = await api("GET", "/v1/secrets");
  if (secrets.some((s) => s.name === "orders-tools")) {
    stop("This workspace already has a secret named `orders-tools` that this script didn't make. Remove it in Studio under Integrations, then run this again.");
  }
  // Written down before it is stored, so a run that stops halfway can carry on next time.
  save({ ORDERS_TOOLS_SECRET: process.env.ORDERS_TOOLS_SECRET ?? randomBytes(24).toString("base64url") });
}

// 2. A secret that only yaaf and this app know. yaaf sends it with every tool call.
const secret = saved.ORDERS_TOOLS_SECRET;
await api("POST", "/v1/secrets", { name: "orders-tools", value: secret, description: "Sent to the orders tool server" });

// 3. The tool server, in the workspace's catalog. sendIdentity adds the user's id to each call.
const server = {
  name: "orders",
  description: "This shop's orders",
  url: TOOLS_URL,
  transport: "streamable-http",
  auth: { type: "workspace-secret", secretRef: "orders-tools", sendIdentity: true },
  accessMode: "opt-in",
  enabled: true,
};
const toolServer = mine ? await api("PUT", `/v1/mcp-servers/${mine.id}`, server) : await api("POST", "/v1/mcp-servers", server);
save({ ORDERS_SERVER_ID: toolServer.id });

// 4. The agent. A new version goes to dev; prod changes only when you promote it.
const spec = agentSpec({ harness: ready.harness, model: process.env.YAAF_MODEL ?? ready.defaultModel, toolServer });
let agentId = saved.YAAF_AGENT_ID;
if (agentId) {
  // An id from another yaaf, or from one that was reset, is not here: make a new agent.
  await api("PUT", `/v1/agents/${agentId}`, spec).catch((err) => {
    if (err.status !== 404) throw err;
    agentId = undefined;
  });
}
if (!agentId) agentId = (await api("POST", "/v1/agents", spec)).id;
save({ YAAF_AGENT_ID: agentId });
await api("POST", `/v1/mcp-servers/${toolServer.id}/grant`, { agentId });

console.log(`Agent ${agentId} runs on ${ready.harness} (${spec.runtime.model}) and calls ${TOOLS_URL}.`);
console.log("Wrote .env. Start the app with `npm start`.");
