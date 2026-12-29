// Your backend: it holds the yaaf API key, serves the page and gives each signed-in user a
// session for one agent.
//
//   YAAF_URL=http://127.0.0.1:8080 YAAF_API_KEY=... YAAF_AGENT_ID=agt_... node server.mjs
import { readFile } from "node:fs/promises";
import { createServer } from "node:http";
import { dirname, extname, join, normalize, sep } from "node:path";
import { fileURLToPath } from "node:url";
import { createYaafServer } from "@yaaf-ai/client/server";

const PORT = Number(process.env.PORT ?? 3002);
const AGENT_ID = process.env.YAAF_AGENT_ID;
if (!AGENT_ID) {
  console.error("Set YAAF_AGENT_ID to the agent to embed (Studio, Agents, the agent's id).");
  process.exit(1);
}

const yaaf = createYaafServer({
  baseUrl: process.env.YAAF_URL ?? "http://127.0.0.1:8080",
  apiKey: process.env.YAAF_API_KEY,
});

// Pages on other origins that may ask for a session. The default is the Vue example.
const ALLOWED_ORIGINS = (process.env.ALLOWED_ORIGINS ?? "http://127.0.0.1:5175").split(",");

// Replace this with your own session lookup.
function currentUserId(_req) {
  return "demo-user";
}

// Another site must not get a session with this user's cookies. Browsers send Origin with
// every POST.
function allowed(req) {
  const { origin, host } = req.headers;
  if (!origin) return false;
  if (ALLOWED_ORIGINS.includes(origin)) return true;
  // A sandboxed frame sends "null", which is no URL.
  return URL.canParse(origin) && new URL(origin).host === host;
}

function json(res, status, body) {
  res.writeHead(status, { "Content-Type": "application/json", "Cache-Control": "no-store" });
  res.end(JSON.stringify(body));
}

// Without a bundler, the browser loads the SDK's files as they are: see the import map in
// index.html.
const ROOTS = {
  "/yaaf-client/": dirname(fileURLToPath(import.meta.resolve("@yaaf-ai/client"))),
  "/": join(dirname(fileURLToPath(import.meta.url)), "public"),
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
  if (req.method === "GET") return file(res, pathname);
  if (req.method !== "POST" || pathname !== "/api/yaaf-session") return res.writeHead(404).end();
  if (!allowed(req)) return json(res, 403, { error: "cross-origin request refused" });
  try {
    json(
      res,
      200,
      await yaaf.createSession({
        endUserId: currentUserId(req),
        agentIds: [AGENT_ID],
        environment: process.env.YAAF_ENVIRONMENT === "dev" ? "dev" : "prod",
      }),
    );
  } catch (err) {
    console.error(err);
    json(res, 502, { error: "The assistant isn't available right now" });
  }
}).listen(PORT, "127.0.0.1", () => console.log(`listening on http://127.0.0.1:${PORT}`));
