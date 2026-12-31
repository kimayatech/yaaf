import { expect, test } from "@playwright/test";
import { spawn, type ChildProcess } from "node:child_process";
import * as http from "node:http";
import type { AddressInfo } from "node:net";
import * as path from "node:path";
import { deleteAgent, testSpec, uniqueName } from "./studio-helpers";

const exampleDir = path.resolve(import.meta.dirname, "../../../examples/embed-javascript");

/** Sits between the page and yaaf, so a test can cut connections and expire tokens. */
async function startProxy(target: string) {
  const expired = new Set<string>();
  const seen = { tokens: new Set<string>(), urls: [] as string[], refused: 0 };
  const streams = new Set<http.ServerResponse>();
  const server = http.createServer((req, res) => {
    const token = req.headers.authorization;
    seen.urls.push(req.url ?? "");
    if (token) seen.tokens.add(token);
    const headers = { ...req.headers };
    if (token && expired.has(token)) {
      headers.authorization = "Bearer an.expired.token"; // yaaf itself refuses it
      seen.refused++;
    }
    const up = http.request(target + req.url, { method: req.method, headers }, (answer) => {
      res.writeHead(answer.statusCode ?? 502, answer.headers);
      answer.pipe(res);
    });
    up.on("error", () => res.destroy());
    res.on("close", () => {
      up.destroy();
      streams.delete(res);
    });
    if (req.url?.includes("/stream")) streams.add(res);
    req.pipe(up);
  });
  await new Promise<void>((r) => server.listen(0, "127.0.0.1", r));
  return {
    url: `http://127.0.0.1:${(server.address() as AddressInfo).port}`,
    seen,
    expireTokens: () => seen.tokens.forEach((t) => expired.add(t)),
    cutStreams: () => {
      const n = streams.size;
      streams.forEach((s) => s.destroy());
      return n;
    },
    close: () => {
      server.closeAllConnections();
      server.close();
    },
  };
}

async function startExample(env: Record<string, string>): Promise<{ proc: ChildProcess; url: string }> {
  const probe = http.createServer().listen(0, "127.0.0.1");
  await new Promise((r) => probe.once("listening", r));
  const port = (probe.address() as AddressInfo).port;
  await new Promise((r) => probe.close(r));
  const proc = spawn(process.execPath, ["server.mjs"], {
    cwd: exampleDir,
    env: { ...process.env, ...env, PORT: String(port) },
    stdio: ["ignore", "pipe", "inherit"],
  });
  await new Promise<void>((resolve, reject) => {
    proc.stdout!.on("data", (d: Buffer) => d.toString().includes("listening") && resolve());
    proc.on("exit", (code) => reject(new Error(`the example's server exited with ${code}`)));
  });
  return { proc, url: `http://127.0.0.1:${port}` };
}

test("plain JavaScript app: reply, approval, in-app action, dropped connection, expired token and reload", async ({
  page,
  request,
  baseURL,
}) => {
  const res = await request.post("/v1/agents", {
    data: testSpec(uniqueName("e2e-js-sdk"), {
      runtime: { harness: "claude-agent-sdk", model: "claude-sonnet-4-6" },
      tools: {
        builtIn: { memory: true, workspace: { enabled: false } },
        appActions: [
          {
            name: "open_record",
            description: "Open a customer on the page",
            inputSchema: { type: "object", properties: { id: { type: "string" } }, required: ["id"] },
          },
        ],
      },
      policies: { approvals: { requireApprovalFor: ["memory_store"] } },
    }),
  });
  expect(res.ok(), await res.text()).toBeTruthy();
  const agent = (await res.json()) as { id: string };
  const proxy = await startProxy(baseURL!);
  const example = await startExample({ YAAF_URL: proxy.url, YAAF_AGENT_ID: agent.id, YAAF_ENVIRONMENT: "dev" });

  try {
    const foreign = await fetch(`${example.url}/api/yaaf-session`, { method: "POST", headers: { Origin: "https://evil.example" } });
    expect(foreign.status).toBe(403);

    await page.goto(example.url);
    const chat = page.getByRole("log");
    const send = async (text: string) => {
      await page.getByLabel("Message").fill(text);
      await page.getByRole("button", { name: "Send" }).click();
    };

    await send("hello from plain JavaScript");
    await expect(chat).toContainText("Acknowledged: hello from plain JavaScript");
    await expect(chat.getByText("hello from plain JavaScript", { exact: true })).toHaveCount(1);

    await send("save memory");
    await page.getByRole("button", { name: "Allow" }).click();
    await expect(chat).toContainText("Tool completed");
    await expect(page.getByRole("button", { name: "Allow" })).toHaveCount(0);

    const customer = page.getByRole("listitem").filter({ hasText: "ACME-7" });
    await expect(customer).not.toHaveAttribute("aria-current");
    await send("open record");
    await expect(customer).toHaveAttribute("aria-current", "true");
    await expect(chat).toContainText("Tool completed: Opened ACME-7");

    // The user stops an answer halfway. What was written stays, and the next message works.
    const stop = page.getByRole("button", { name: "Stop" });
    await expect(stop).toBeHidden();
    await send("Take your time with this one");
    const answer = chat.locator("p.agent").last();
    await expect(answer).toContainText("Acknowledged");
    await expect(page.getByRole("status")).toHaveText("Working…");
    await stop.click();
    await expect(chat.getByText("Stopped", { exact: true })).toBeVisible();
    await expect(stop).toBeHidden();
    await expect(page.getByRole("status")).toHaveText("");
    await expect(answer).not.toContainText("this one");
    await send("after the stop");
    await expect(chat).toContainText("Acknowledged: after the stop");
    await expect(chat.getByText("Stopped", { exact: true })).toHaveCount(1);

    // The connection drops, and what the agent wrote meanwhile arrives after it.
    expect(proxy.cutStreams()).toBe(1);
    await send("sent while disconnected");
    await expect(chat).toContainText("Acknowledged: sent while disconnected");

    // Every token so far expires: the page gets a new session by itself.
    proxy.expireTokens();
    const before = proxy.seen.tokens.size;
    await send("sent with an expired token");
    await expect(chat).toContainText("Acknowledged: sent with an expired token");
    expect(proxy.seen.refused).toBeGreaterThan(0);
    expect(proxy.seen.tokens.size).toBe(before + 1);

    await page.reload();
    await expect(chat).toContainText("Acknowledged: sent with an expired token");
    await expect(customer, "a replayed action doesn't run again").not.toHaveAttribute("aria-current");

    for (const url of proxy.seen.urls) expect(url).not.toMatch(/token=|ey[A-Za-z0-9_-]+\./);
    expect(await page.evaluate(() => JSON.stringify([{ ...localStorage }, { ...sessionStorage }]))).not.toMatch(/ey[A-Za-z0-9_-]+\./);
  } finally {
    example.proc.kill();
    proxy.close();
    await deleteAgent(request, agent.id);
  }
});
