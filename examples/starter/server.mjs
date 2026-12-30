// A small product with an agent in it. One process, so that the example stays short:
//
//   /            the page: the signed-in customer's orders, and the assistant beside them
//   /api/...     the product's own API, behind its own sign-in
//   /api/yaaf-session   gives the signed-in customer a session with the agent
//   /mcp         the tool server yaaf calls when the agent uses a tool
//
// Run `npm run setup` once, then `npm start`.
import { existsSync } from "node:fs";
import { readFile } from "node:fs/promises";
import { createServer } from "node:http";
import { dirname, extname, join, normalize, sep } from "node:path";
import { fileURLToPath } from "node:url";
import { createYaafServer } from "@yaaf-ai/client/server";
import { USERS, listOrders } from "./orders.mjs";
import { fromYaaf, handleTools } from "./tools.mjs";

const here = dirname(fileURLToPath(import.meta.url));
// `npm run setup` writes the ids of what it made and the tool server's secret here.
if (existsSync(join(here, ".env"))) process.loadEnvFile(join(here, ".env"));

const PORT = Number(process.env.PORT ?? 3003);
const { YAAF_AGENT_ID: AGENT_ID, ORDERS_TOOLS_SECRET: TOOLS_SECRET } = process.env;
if (!AGENT_ID || !TOOLS_SECRET) {
  console.error("Run `npm run setup` first: it creates the agent and writes .env.");
  process.exit(1);
}

const yaaf = createYaafServer({
  baseUrl: process.env.YAAF_URL ?? "http://127.0.0.1:8080",
  apiKey: process.env.YAAF_API_KEY,
});

// The product's sign-in. A cookie that names the user stands in for yours: replace it with
// your session lookup, and never take the user from the request's body.
function currentUser(req) {
  const user = /(?:^|;\s*)user=([a-z]+)/.exec(req.headers.cookie ?? "")?.[1];
  return USERS.includes(user) ? user : undefined;
}

// Another site must not act with this user's cookie. Browsers send Origin with every POST.
function sameOrigin(req) {
  const { origin, host } = req.headers;
  return Boolean(origin) && URL.canParse(origin) && new URL(origin).host === host;
}

function json(res, status, body, headers = {}) {
  res.writeHead(status, { "Content-Type": "application/json", "Cache-Control": "no-store", ...headers });
  res.end(body === undefined ? "" : JSON.stringify(body));
}

async function readJson(req) {
  let raw = "";
  req.setEncoding("utf8"); // so a character split between two chunks stays whole
  for await (const chunk of req) {
    raw += chunk;
    if (raw.length > 1_000_000) throw new Error("too large");
  }
  return raw ? JSON.parse(raw) : undefined;
}

// Without a bundler, the browser loads the SDK's files as they are: see the import map in
// index.html.
const ROOTS = {
  "/yaaf-client/": dirname(fileURLToPath(import.meta.resolve("@yaaf-ai/client"))),
  "/": join(here, "public"),
};
const TYPES = { ".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8" };

async function file(res, path) {
  const prefix = Object.keys(ROOTS).find((p) => path.startsWith(p));
  const root = ROOTS[prefix];
  const name = normalize(join(root, path.slice(prefix.length) || "index.html"));
  if (!name.startsWith(root + sep) || !TYPES[extname(name)]) return res.writeHead(404).end();
  try {
    let body = await readFile(name, "utf8");
    if (name.endsWith(".html")) body = body.replace("%AGENT_ID%", encodeURIComponent(AGENT_ID));
    res.writeHead(200, { "Content-Type": TYPES[extname(name)] });
    res.end(body);
  } catch {
    res.writeHead(404).end();
  }
}

createServer(async (req, res) => {
  if (!URL.canParse(req.url, "http://localhost")) return json(res, 400, { error: "bad address" });
  const { pathname } = new URL(req.url, "http://localhost");
  try {
    // yaaf calls this one, with the secret. It has no cookie and no Origin.
    if (pathname === "/mcp") {
      if (req.method !== "POST") return res.writeHead(405).end();
      // Refuse other callers before reading what they sent.
      if (!fromYaaf(req, TOOLS_SECRET)) return json(res, 401, { error: "unauthorized" });
      let message;
      try {
        message = await readJson(req);
      } catch {
        return json(res, 400, { error: "bad request" });
      }
      const { status, body } = handleTools(req, message, TOOLS_SECRET);
      return json(res, status, body);
    }

    if (req.method === "GET" && pathname === "/api/me") return json(res, 200, { user: currentUser(req) ?? null });
    if (req.method === "GET" && pathname === "/api/orders") {
      const user = currentUser(req);
      return user ? json(res, 200, { orders: listOrders(user) }) : json(res, 401, { error: "sign in first" });
    }
    if (req.method === "GET") return file(res, pathname);
    if (req.method !== "POST") return res.writeHead(405).end();
    if (!sameOrigin(req)) return json(res, 403, { error: "cross-origin request refused" });

    if (pathname === "/api/sign-in") {
      const { user } = (await readJson(req)) ?? {};
      if (!USERS.includes(user)) return json(res, 400, { error: "no such user" });
      return json(res, 200, { user }, { "Set-Cookie": `user=${user}; Path=/; HttpOnly; SameSite=Lax` });
    }
    if (pathname === "/api/yaaf-session") {
      const user = currentUser(req);
      if (!user) return json(res, 401, { error: "sign in first" });
      // The id you pass here is the one your tool server gets back with every tool call.
      const session = await yaaf.createSession({
        endUserId: user,
        agentIds: [AGENT_ID],
        // New agents are on dev. Leave this out once you have promoted a version to prod.
        environment: process.env.YAAF_ENVIRONMENT === "prod" ? "prod" : "dev",
      });
      return json(res, 200, session);
    }
    res.writeHead(404).end();
  } catch (err) {
    console.error(err);
    json(res, 502, { error: "Something went wrong" });
  }
}).listen(PORT, process.env.HOST ?? "127.0.0.1", () => console.log(`listening on http://127.0.0.1:${PORT}`));
