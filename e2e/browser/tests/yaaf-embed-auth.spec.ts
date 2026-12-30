import { expect, test } from "@playwright/test";
import { spawn, execSync, type ChildProcess } from "node:child_process";
import * as fs from "node:fs";
import * as http from "node:http";
import * as path from "node:path";
import { deleteAgent, testSpec, uniqueName } from "./studio-helpers";

const repoRoot = path.resolve(import.meta.dirname, "../../..");
const embedDir = path.join(repoRoot, "examples", "embed-quickstart");
const embedDist = path.join(embedDir, "dist");

function startStaticWithProxy(distDir: string, apiTarget: string): Promise<{ server: http.Server; url: string }> {
  const mime: Record<string, string> = {
    ".html": "text/html; charset=utf-8",
    ".js": "application/javascript; charset=utf-8",
    ".css": "text/css; charset=utf-8",
    ".svg": "image/svg+xml",
    ".json": "application/json",
  };
  return new Promise((resolve, reject) => {
    const server = http.createServer(async (req, res) => {
      const reqUrl = req.url ?? "/";
      if (reqUrl.startsWith("/api/")) {
        try {
          const upstream = await fetch(`${apiTarget}${reqUrl}`, {
            method: req.method,
            headers: {
              ...(req.headers.origin ? { origin: req.headers.origin } : {}),
              ...(req.headers["content-type"] ? { "content-type": String(req.headers["content-type"]) } : {}),
            },
          });
          const body = await upstream.text();
          res.writeHead(upstream.status, {
            "Content-Type": upstream.headers.get("content-type") ?? "application/json",
            ...(upstream.headers.get("cache-control") ? { "Cache-Control": upstream.headers.get("cache-control")! } : {}),
          });
          res.end(body);
        } catch (err) {
          res.writeHead(502).end(JSON.stringify({ error: String(err) }));
        }
        return;
      }
      const clean = reqUrl === "/" ? "/index.html" : reqUrl.split("?")[0];
      const file = path.join(distDir, path.normalize(clean));
      if (!file.startsWith(distDir) || !fs.existsSync(file)) {
        res.writeHead(404).end("not found");
        return;
      }
      res.writeHead(200, { "Content-Type": mime[path.extname(file)] ?? "application/octet-stream" });
      fs.createReadStream(file).pipe(res);
    });
    server.on("error", reject);
    server.listen(0, "127.0.0.1", () => {
      const addr = server.address();
      if (!addr || typeof addr === "string") return reject(new Error("no address"));
      resolve({ server, url: `http://127.0.0.1:${addr.port}` });
    });
  });
}

function getFreePort(): Promise<number> {
  return new Promise((resolve, reject) => {
    const s = http.createServer();
    s.listen(0, "127.0.0.1", () => {
      const addr = s.address();
      if (!addr || typeof addr === "string") return reject(new Error("no port"));
      const port = addr.port;
      s.close(() => resolve(port));
    });
  });
}

async function startEmbedBackend(opts: {
  yaafUrl: string;
  agentId: string;
  allowedOrigin: string;
  port: number;
}): Promise<ChildProcess> {
  const proc = spawn(process.execPath, [path.join(embedDir, "server.mjs")], {
    env: {
      ...process.env,
      YAAF_URL: opts.yaafUrl,
      YAAF_AGENT_ID: opts.agentId,
      YAAF_ENVIRONMENT: "prod",
      ALLOWED_ORIGINS: opts.allowedOrigin,
      PORT: String(opts.port),
    },
    stdio: ["ignore", "pipe", "pipe"],
  });
  await new Promise<void>((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error("embed server.mjs timed out starting")), 10_000);
    proc.stdout?.on("data", (chunk: Buffer) => {
      if (chunk.toString().includes("assistant session server on")) {
        clearTimeout(timer);
        resolve();
      }
    });
    proc.on("exit", (code) => {
      clearTimeout(timer);
      reject(new Error(`embed server.mjs exited early with code ${code}`));
    });
  });
  return proc;
}

test.beforeAll(() => {
  if (!fs.existsSync(path.join(embedDist, "index.html"))) {
    execSync("npm run build:examples", { cwd: repoRoot, stdio: "inherit" });
  }
});

test("embed quickstart: CSRF/no-store guard, prod routing, header-authenticated SSE, and closed-stream banner", async ({
  page,
  request,
  baseURL,
}) => {
  const yaafUrl = baseURL!;
  const res = await request.post("/v1/agents", {
    data: testSpec(uniqueName("e2e-embed"), { runtime: { harness: "demo", model: "demo" } }),
  });
  expect(res.ok(), await res.text()).toBeTruthy();
  const agent = (await res.json()) as { id: string };

  const backendPort = await getFreePort();
  const backendUrl = `http://127.0.0.1:${backendPort}`;
  const frontend = await startStaticWithProxy(embedDist, backendUrl);
  let backendProc: ChildProcess | undefined;

  try {
    backendProc = await startEmbedBackend({
      yaafUrl,
      agentId: agent.id,
      allowedOrigin: frontend.url,
      port: backendPort,
    });

    // 1. CSRF check: missing or foreign Origin is refused with 403.
    const noOrigin = await fetch(`${backendUrl}/api/assistant-session`, { method: "POST" });
    expect(noOrigin.status).toBe(403);
    const badOrigin = await fetch(`${backendUrl}/api/assistant-session`, {
      method: "POST",
      headers: { Origin: "https://evil.example" },
    });
    expect(badOrigin.status).toBe(403);

    // 2. Allowed Origin gets 200 with Cache-Control: no-store, but prod is not deployed yet -> 409 on send.
    const okSession = await fetch(`${backendUrl}/api/assistant-session`, {
      method: "POST",
      headers: { Origin: frontend.url },
    });
    expect(okSession.status).toBe(200);
    expect(okSession.headers.get("cache-control")).toContain("no-store");
    const preProd = (await okSession.json()) as { token: string; threadId: string };
    const preSend = await fetch(`${yaafUrl}/v1/threads/${preProd.threadId}/messages`, {
      method: "POST",
      headers: { "Content-Type": "application/json", Authorization: `Bearer ${preProd.token}` },
      body: JSON.stringify({ content: "before promote" }),
    });
    expect(preSend.status).toBe(409);

    // 3. Promote v1 to prod so end-user embeds can run.
    const promote = await request.post(`/v1/agents/${agent.id}/promote`, {
      data: { environment: "prod", version: 1, note: "embed prod deploy" },
    });
    expect(promote.ok(), await promote.text()).toBeTruthy();

    // 4. Open the real embed-quickstart page in Chromium and verify header-only auth (no access_token in URLs).
    const streamRequests: { url: string; auth?: string }[] = [];
    page.on("request", (r) => {
      if (r.url().includes("/stream")) {
        streamRequests.push({ url: r.url(), auth: r.headers()["authorization"] });
      }
    });

    await page.goto(frontend.url);
    await expect(page.getByTestId("yaaf-chat")).toBeVisible();
    await page.getByTestId("chat-input").fill("Hello from embedded quickstart");
    await page.getByTestId("chat-send-btn").click();
    await expect(page.getByTestId("chat-messages")).toContainText('You said: "Hello from embedded quickstart"');
    await expect(page.getByTestId("chat-messages")).toContainText("demo harness");
    // The product's own users don't see which harness and model answered, or what it took.
    await expect(page.getByTestId("assistant-message")).toHaveAttribute("data-state", "completed");
    for (const id of ["turn-harness-badge", "usage-metrics-badge", "composer-hint"]) {
      await expect(page.getByTestId(id)).toHaveCount(0);
    }

    expect(streamRequests.length).toBeGreaterThan(0);
    for (const sr of streamRequests) {
      expect(sr.url, "JWT must never be placed in query string").not.toContain("access_token=");
      expect(sr.auth, "SSE fetch must send Authorization: Bearer <jwt>").toMatch(/^Bearer [^.]+\.[^.]+\.[^.]+$/);
    }

    // 5. Simulate an expired token (HTTP 401 on stream): YaafChat must show the closed-stream banner and stop retrying.
    let closedAttempts = 0;
    await page.route(
      (u) => u.pathname.endsWith("/stream"),
      async (route) => {
        closedAttempts++;
        await route.fulfill({ status: 401, json: { error: "token expired" } });
      },
    );
    await page.reload();
    await expect(page.getByTestId("yaaf-stream-closed")).toBeVisible();
    await page.waitForTimeout(1_500);
    expect(closedAttempts).toBe(1);
  } finally {
    backendProc?.kill("SIGTERM");
    // close() alone waits for a connection the browser opened ahead of time and never used.
    const closed = new Promise<void>((resolve) => frontend.server.close(() => resolve()));
    frontend.server.closeAllConnections();
    await closed;
    await deleteAgent(request, agent.id);
  }
});
