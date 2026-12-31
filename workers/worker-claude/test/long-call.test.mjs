// A tool call can wait minutes for a person or for the app the agent is embedded in. This
// runs the built worker with the real Claude Agent SDK against a fake model API and a
// fake agent plane that answers after the SDK's own limit, which is lowered for the test.
import { test } from "node:test";
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import http from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";

const LIMIT_MS = 1000;
const WAIT_MS = Number(process.env.YAAF_TEST_WAIT_MS ?? 3000);

async function listen(handler) {
  const server = http.createServer(async (req, res) => {
    let body = "";
    for await (const chunk of req) body += chunk;
    handler(req, res, body ? JSON.parse(body) : undefined);
  });
  await new Promise((ok) => server.listen(0, "127.0.0.1", ok));
  return { url: `http://127.0.0.1:${server.address().port}`, close: () => (server.closeAllConnections(), server.close()) };
}

test("a tool call may take longer than the SDK's default limit", { timeout: WAIT_MS + 60_000 }, async (t) => {
  let toolResult;
  const model = await listen((req, res, body) => {
    if (!req.url.startsWith("/v1/messages") || req.url.includes("count_tokens")) return res.writeHead(404).end("{}");
    const results = body.messages.flatMap((m) => (Array.isArray(m.content) ? m.content : [])).filter((b) => b.type === "tool_result");
    if (results.length) toolResult = JSON.stringify(results.at(-1));
    const useTool = !results.length && body.tools?.some((tool) => tool.name === "mcp__yaaf__app__open");
    const block = useTool ? { type: "tool_use", id: "toolu_1", name: "mcp__yaaf__app__open", input: {} } : { type: "text", text: "" };
    const events = [
      { type: "message_start", message: { id: "msg_1", type: "message", role: "assistant", model: body.model, content: [], stop_reason: null, usage: { input_tokens: 1, output_tokens: 1 } } },
      { type: "content_block_start", index: 0, content_block: block },
      { type: "content_block_delta", index: 0, delta: useTool ? { type: "input_json_delta", partial_json: "{}" } : { type: "text_delta", text: "ok" } },
      { type: "content_block_stop", index: 0 },
      { type: "message_delta", delta: { stop_reason: useTool ? "tool_use" : "end_turn" }, usage: { output_tokens: useTool ? 500 : 7 } },
      { type: "message_stop" },
    ];
    res.writeHead(200, { "content-type": "text/event-stream" });
    res.end(events.map((e) => `event: ${e.type}\ndata: ${JSON.stringify(e)}\n\n`).join(""));
  });
  const plane = await listen((req, res, body) => {
    if (req.method !== "POST") return res.writeHead(405).end();
    if (body.id === undefined) return res.writeHead(202).end();
    const answer = (result) => res.end(JSON.stringify({ jsonrpc: "2.0", id: body.id, result }));
    res.writeHead(200, { "content-type": "application/json" });
    if (body.method === "initialize") return answer({ protocolVersion: "2025-03-26", capabilities: { tools: {} }, serverInfo: { name: "fake", version: "1" } });
    if (body.method === "tools/list") return answer({ tools: [{ name: "app__open", description: "Open", inputSchema: { type: "object", properties: {} } }] });
    // As the agent plane does: spaces until there is a result.
    const alive = setInterval(() => res.write(" "), Math.min(WAIT_MS / 3, 15_000));
    setTimeout(() => (clearInterval(alive), answer({ content: [{ type: "text", text: "opened it" }] })), WAIT_MS);
  });
  const dir = mkdtempSync(join(tmpdir(), "yaaf-claude-"));
  t.after(() => (model.close(), plane.close(), rmSync(dir, { recursive: true, force: true })));

  const child = spawn(process.execPath, [fileURLToPath(new URL("../dist/index.js", import.meta.url))], {
    env: {
      PATH: process.env.PATH, HOME: dir, NO_PROXY: "127.0.0.1", YAAF_CLAUDE_MODE: "agent-sdk", ANTHROPIC_API_KEY: "test",
      ANTHROPIC_BASE_URL: model.url, MCP_TOOL_TIMEOUT: String(LIMIT_MS), CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: "1",
    },
    stdio: ["pipe", "pipe", "pipe"],
  });
  let out = "";
  let err = "";
  child.stdout.on("data", (b) => (out += b));
  child.stderr.on("data", (b) => (err += b));
  child.stdin.end(JSON.stringify({
    type: "start_run",
    startRun: {
      runId: "run_1", threadId: "thr_1", endUserId: "u", prompt: "open it", workspaceDir: dir, mcpProxyUrl: plane.url, sessionToken: "s",
      agent: {
        metadata: { id: "agt_1", name: "a" }, instructions: { system: "x" }, runtime: { harness: "claude-agent-sdk", model: "claude-sonnet-5" },
        tools: { builtIn: { memory: false, workspace: { enabled: false } } }, policies: {},
      },
    },
  }) + "\n");
  await new Promise((ok) => child.on("close", ok));
  assert.match(toolResult ?? "", /opened it/, `the model got: ${toolResult}\n${out}\n${err}`);

  // A run stopped while the tool waits must already have the first model call's tokens:
  // they are reported when the call ends, not with the run's result.
  const events = out.split("\n").filter(Boolean).map((l) => JSON.parse(l));
  const toolDone = events.findIndex((e) => e.type === "tool.call.result");
  const before = events.slice(0, toolDone).filter((e) => e.type === "usage.metrics");
  assert.equal(before.reduce((n, e) => n + e.payload.outputTokens, 0), 500, JSON.stringify(before));
  // And the whole run is counted once.
  const all = events.filter((e) => e.type === "usage.metrics");
  assert.equal(all.reduce((n, e) => n + e.payload.outputTokens, 0), 507, JSON.stringify(all));
});
