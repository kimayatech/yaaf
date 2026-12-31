// Claude Code can move a command that reaches its timeout to the background and then waits
// for it, which held a run open after its answer. This runs the built worker with the real
// Claude Agent SDK against a fake model API that asks for a command that takes too long.
import { test } from "node:test";
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import http from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";

const COMMAND_SECONDS = 25;

async function listen(handler) {
  const server = http.createServer(async (req, res) => {
    let body = "";
    for await (const chunk of req) body += chunk;
    handler(req, res, body ? JSON.parse(body) : undefined);
  });
  await new Promise((ok) => server.listen(0, "127.0.0.1", ok));
  return { url: `http://127.0.0.1:${server.address().port}`, close: () => (server.closeAllConnections(), server.close()) };
}

for (const [name, timeout, sandboxTimeoutSec] of [
  ["a command that reaches its timeout doesn't keep the run open", { timeout: 1000 }, 120],
  ["a command without a timeout is stopped before the run's time limit", {}, 4],
  ["a command can't ask for more time than the run has", { timeout: 600_000 }, 4],
]) test(name, { timeout: 60_000 }, async (t) => {
  let toolResult;
  const model = await listen((req, res, body) => {
    if (!req.url.startsWith("/v1/messages") || req.url.includes("count_tokens")) return res.writeHead(404).end("{}");
    const results = body.messages.flatMap((m) => (Array.isArray(m.content) ? m.content : [])).filter((b) => b.type === "tool_result");
    if (results.length) toolResult = JSON.stringify(results.at(-1));
    const useTool = !results.length && body.tools?.some((tool) => tool.name === "Bash");
    const input = { command: `node -e "setTimeout(() => {}, ${COMMAND_SECONDS * 1000})"`, ...timeout, description: "Wait" };
    const events = [
      { type: "message_start", message: { id: "msg_1", type: "message", role: "assistant", model: body.model, content: [], stop_reason: null, usage: { input_tokens: 1, output_tokens: 1 } } },
      { type: "content_block_start", index: 0, content_block: useTool ? { type: "tool_use", id: "toolu_1", name: "Bash", input: {} } : { type: "text", text: "" } },
      { type: "content_block_delta", index: 0, delta: useTool ? { type: "input_json_delta", partial_json: JSON.stringify(input) } : { type: "text_delta", text: "done" } },
      { type: "content_block_stop", index: 0 },
      { type: "message_delta", delta: { stop_reason: useTool ? "tool_use" : "end_turn" }, usage: { output_tokens: 5 } },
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
    return answer({ tools: [] });
  });
  const dir = mkdtempSync(join(tmpdir(), "yaaf-claude-"));
  t.after(() => (model.close(), plane.close(), rmSync(dir, { recursive: true, force: true })));

  const child = spawn(process.execPath, [fileURLToPath(new URL("../dist/index.js", import.meta.url))], {
    env: {
      PATH: process.env.PATH, HOME: dir, NO_PROXY: "127.0.0.1", YAAF_CLAUDE_MODE: "agent-sdk", ANTHROPIC_API_KEY: "test",
      ANTHROPIC_BASE_URL: model.url, CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: "1",
    },
    stdio: ["pipe", "pipe", "pipe"],
  });
  let out = "";
  let err = "";
  child.stdout.on("data", (b) => (out += b));
  child.stderr.on("data", (b) => (err += b));
  const started = Date.now();
  child.stdin.end(JSON.stringify({
    type: "start_run",
    startRun: {
      runId: "run_1", threadId: "thr_1", endUserId: "u", prompt: "wait", workspaceDir: dir, mcpProxyUrl: plane.url, sessionToken: "s",
      agent: {
        metadata: { id: "agt_1", name: "a" }, instructions: { system: "x" }, runtime: { harness: "claude-agent-sdk", model: "claude-sonnet-5" },
        tools: { builtIn: { memory: false, workspace: { enabled: true, bash: true } } }, policies: { budgets: { sandboxTimeoutSec } },
      },
    },
  }) + "\n");
  await new Promise((ok) => child.on("close", ok));
  const seconds = (Date.now() - started) / 1000;
  assert.match(toolResult ?? "", /timed out/i, `the model got: ${toolResult}\n${out}\n${err}`);
  assert.doesNotMatch(toolResult, /background/i);
  assert.match(out, /"run.completed"/, `${out}\n${err}`);
  assert.ok(seconds < 15, `the run took ${seconds} seconds`);
});
