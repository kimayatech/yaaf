import { createServer } from "node:http";

export const jwt = (n, exp = Math.floor(Date.now() / 1000) + 3600) =>
  `h.${Buffer.from(JSON.stringify({ sub: "u", exp })).toString("base64url")}.${n}`;

export async function until(check, what = "condition", ms = 5000) {
  const end = Date.now() + ms;
  for (;;) {
    const v = check();
    if (v) return v;
    if (Date.now() > end) throw new Error(`timed out waiting for ${what}`);
    await new Promise((r) => setTimeout(r, 5));
  }
}

/** A small yaaf that a test drives: it keeps events and streams them. */
export async function fakeYaaf(t) {
  const y = {
    events: [],
    requests: [],
    streams: new Set(),
    refuse: new Set(), // tokens
    replies: [], // {match, status, headers, body, drop} used once each, first match wins
    files: [],
    send(type, payload = {}, runId = "run_1") {
      const ev = { id: `e${y.events.length}`, seq: y.events.length + 1, runId, threadId: "thr_1", type, timestamp: new Date().toISOString(), payload };
      y.events.push(ev);
      for (const s of y.streams) s.write(`id: ${ev.seq}\nevent: ${type}\ndata: ${JSON.stringify(ev)}\n\n`);
      return ev;
    },
    dropStreams() {
      for (const s of y.streams) s.destroy();
      y.streams.clear();
    },
    to: (path, method = "POST") => y.requests.filter((r) => r.path.startsWith(path) && r.method === method),
  };
  const runs = new Map();
  const server = createServer(async (req, res) => {
    let raw = "";
    for await (const c of req) raw += c;
    const url = new URL(req.url, "http://x");
    const r = { method: req.method, path: url.pathname, query: url.search, headers: req.headers, token: req.headers.authorization?.slice(7), body: raw ? JSON.parse(raw) : undefined };
    y.requests.push(r);
    const reply = (status, body, headers = {}) => {
      res.writeHead(status, { "Content-Type": "application/json", ...headers });
      res.end(JSON.stringify(body));
    };
    if (y.refuse.has(r.token)) return reply(401, { error: "expired", code: "token_invalid" });
    const i = y.replies.findIndex((x) => r.method + " " + r.path === x.match);
    if (i >= 0) {
      const [x] = y.replies.splice(i, 1);
      if (x.drop) return req.socket.destroy();
      return reply(x.status, x.body, x.headers);
    }
    if (r.path.endsWith("/stream")) {
      const after = Number(url.searchParams.get("afterSeq") ?? 0);
      res.writeHead(200, { "Content-Type": "text/event-stream" });
      res.write(": ping\n\n");
      for (const ev of y.events) if (ev.seq > after) res.write(`data: ${JSON.stringify(ev)}\n\n`);
      y.streams.add(res);
      res.on("close", () => y.streams.delete(res));
      return;
    }
    if (r.path === "/v1/threads" && r.method === "POST") return reply(201, { id: "thr_1", agentId: r.body.agentId });
    if (r.path.endsWith("/messages")) {
      const id = r.body.messageId;
      if (!runs.has(id)) runs.set(id, `run_${runs.size + 1}`);
      return reply(202, { runId: runs.get(id) });
    }
    if (r.path.endsWith("/attachments")) {
      y.files.push({ name: r.body.name, sizeBytes: 1, contentType: "text/plain", source: "user", updatedAt: "" });
      return reply(201, y.files.at(-1));
    }
    if (r.path.endsWith("/artifacts")) return reply(200, { artifacts: y.files });
    if (r.path === "/v1/auth/end-user-token") return reply(200, { token: jwt("s"), expiresIn: 3600 });
    reply(200, {});
  });
  await new Promise((r) => server.listen(0, "127.0.0.1", r));
  y.url = `http://127.0.0.1:${server.address().port}`;
  t.after(() => {
    server.closeAllConnections();
    server.close();
  });
  return y;
}
