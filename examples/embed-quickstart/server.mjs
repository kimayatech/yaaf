// The part of your backend that talks to yaaf. It runs with a yaaf API key,
// which never reaches the browser, and hands each signed-in user a short-lived
// end-user token scoped to one agent.
//
//   YAAF_URL=http://127.0.0.1:8080 YAAF_API_KEY=... YAAF_AGENT_ID=agt_... node server.mjs
import { createServer } from "node:http";

const YAAF_URL = (process.env.YAAF_URL ?? "http://127.0.0.1:8080").replace(/\/$/, "");
const YAAF_API_KEY = process.env.YAAF_API_KEY ?? "";
const AGENT_ID = process.env.YAAF_AGENT_ID ?? "";
// "prod" (default) runs the version you promoted; "dev" runs the dev deployment.
const ENVIRONMENT = process.env.YAAF_ENVIRONMENT ?? "prod";
const PORT = Number(process.env.PORT ?? 3001);
// Pages allowed to ask for a session, besides this server's own origin. The
// default is the Vite dev server. Set ALLOWED_ORIGINS=https://app.example.com
// (comma-separated) in production.
const ALLOWED_ORIGINS = new Set(
  (process.env.ALLOWED_ORIGINS ?? "http://127.0.0.1:5174,http://localhost:5174")
    .split(",")
    .map((o) => o.trim().replace(/\/$/, ""))
    .filter(Boolean),
);
// How long to wait for yaaf before giving up on a request.
const YAAF_TIMEOUT_MS = Number(process.env.YAAF_TIMEOUT_MS ?? 10_000);

if (!AGENT_ID) {
  console.error("Set YAAF_AGENT_ID to the agent to embed (Studio → Agents → the agent's id).");
  process.exit(1);
}

async function yaaf(path, body, token) {
  const res = await fetch(`${YAAF_URL}${path}`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      ...(token ? { Authorization: `Bearer ${token}` } : {}),
      ...(!token && YAAF_API_KEY ? { "X-Yaaf-API-Key": YAAF_API_KEY } : {}),
    },
    body: JSON.stringify(body),
    signal: AbortSignal.timeout(YAAF_TIMEOUT_MS),
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error ?? `yaaf answered HTTP ${res.status}`);
  return data;
}

// The endpoint hands out a token for the signed-in user, so another site must
// not be able to call it with that user's cookies (CSRF). Browsers always send
// Origin on a cross-site POST; it must be this site or one you allow.
function sameSiteRequest(req) {
  const origin = req.headers.origin;
  if (!origin) return false;
  if (ALLOWED_ORIGINS.has(origin)) return true;
  try {
    return new URL(origin).host === req.headers.host;
  } catch {
    return false;
  }
}

// Tokens are per user and short-lived: never let a browser or proxy cache them.
function sendJSON(res, status, body) {
  res.writeHead(status, { "Content-Type": "application/json", "Cache-Control": "no-store" });
  res.end(JSON.stringify(body));
}

// Replace with your own session lookup. Here every visitor is "demo-user".
function currentUserId(_req) {
  return "demo-user";
}

createServer(async (req, res) => {
  if (req.method !== "POST" || req.url !== "/api/assistant-session") {
    res.writeHead(404).end();
    return;
  }
  if (!sameSiteRequest(req)) {
    sendJSON(res, 403, { error: "cross-origin request refused" });
    return;
  }
  try {
    const userId = currentUserId(req);
    // 1. Mint an end-user token for this user and agent (valid for an hour).
    const { token } = await yaaf("/v1/auth/end-user-token", {
      endUserId: userId,
      agentIds: [AGENT_ID],
      environment: ENVIRONMENT,
    });
    // 2. Start a thread as that user. A real app would store and reuse it.
    const thread = await yaaf("/v1/threads", { agentId: AGENT_ID }, token);
    sendJSON(res, 200, { baseUrl: YAAF_URL, token, threadId: thread.id });
  } catch (err) {
    // The details are for your logs, not for the visitor's browser.
    console.error("assistant session:", err);
    const timedOut = err?.name === "TimeoutError";
    sendJSON(res, timedOut ? 504 : 502, { error: timedOut ? "yaaf did not answer in time" : "could not start the assistant" });
  }
}).listen(PORT, "127.0.0.1", () => {
  console.log(`assistant session server on http://127.0.0.1:${PORT} (yaaf at ${YAAF_URL}, ${ENVIRONMENT})`);
});
