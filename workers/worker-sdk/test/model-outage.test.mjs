// The built workers against a model that is away for a moment, stops halfway or answers badly.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

const workers = fileURLToPath(new URL("../../", import.meta.url));
const python = process.env.YAAF_PYTHON || "python3";
const harnesses = {
  "openai-agents": [process.execPath, path.join(workers, "worker-openai/dist/index.js")],
  pi: [process.execPath, path.join(workers, "worker-pi/dist/index.js")],
  "google-adk": [python, path.join(workers, "worker-python/worker.py")],
};

const sse = (res, events, end) => {
  res.writeHead(200, { "content-type": "text/event-stream" });
  for (const e of events) res.write(`${e.type ? `event: ${e.type}\n` : ""}data: ${JSON.stringify(e)}\n\n`);
  if (end === "drop") setTimeout(() => res.socket.destroy(), 50);
  else if (end === "quiet") res.end();
  else res.end("data: [DONE]\n\n");
};

function chat(res, move) {
  const chunk = (delta, finish_reason = null) => ({ id: "c", object: "chat.completion.chunk", created: 1, model: "m", choices: [{ index: 0, delta, finish_reason }] });
  if (move.cut) return sse(res, [chunk({ role: "assistant", content: "par" })], move.cut);
  if (move.broken) return sse(res, [{ error: move.broken }], "quiet");
  if (move.empty) return sse(res, [chunk({ role: "assistant" }), chunk({}, "stop")]);
  if (move.long) return sse(res, [chunk({ role: "assistant", content: move.long }), chunk({}, "length")]);
  if (move.call !== undefined) {
    const call = { index: 0, id: "call_1", type: "function", function: { name: "note", arguments: move.call } };
    return sse(res, [chunk({ role: "assistant", tool_calls: [call] }), chunk({}, "tool_calls")]);
  }
  sse(res, [chunk({ role: "assistant", content: move.say }), chunk({}, "stop")]);
}

function responses(res, move) {
  const usage = { input_tokens: 5, output_tokens: 5, total_tokens: 10, input_tokens_details: { cached_tokens: 0 }, output_tokens_details: { reasoning_tokens: 0 } };
  const response = { id: "resp_1", object: "response", created_at: 1, model: "m", status: "in_progress", output: [], usage: null };
  const created = { type: "response.created", sequence_number: 0, response };
  const item = move.call !== undefined
    ? { type: "function_call", id: "fc_1", call_id: "call_1", name: "note", arguments: move.call, status: "completed" }
    : { type: "message", id: "msg_1", role: "assistant", status: "completed", content: [{ type: "output_text", text: move.say ?? "par", annotations: [] }] };
  const delta = { type: "response.output_text.delta", sequence_number: 1, item_id: "msg_1", output_index: 0, content_index: 0, delta: move.say ?? "par" };
  if (move.cut) return sse(res, [created, delta], move.cut);
  if (move.failed) return sse(res, [created, { type: "response.failed", sequence_number: 3, response: { ...response, status: "failed", error: move.failed } }], "quiet");
  if (move.long) {
    const cut = { ...response, status: "incomplete", incomplete_details: { reason: "max_output_tokens" }, usage };
    return sse(res, [created, { ...delta, delta: move.long }, { type: "response.incomplete", sequence_number: 3, response: cut }], "quiet");
  }
  if (move.broken) return sse(res, [created, { ...move.broken, type: "error", sequence_number: 1, param: null, code: String(move.broken.code) }], "quiet");
  if (move.event) return sse(res, [created, move.event], "quiet");
  const output = move.empty ? [] : [item];
  sse(res, [
    created,
    ...(move.say ? [delta] : []),
    ...output.map((o) => ({ type: "response.output_item.done", sequence_number: 2, output_index: 0, item: o })),
    { type: "response.completed", sequence_number: 3, response: { ...response, status: "completed", output, usage } },
  ], "quiet");
}

/** Runs a worker against a model that does one move after the other. */
async function run(t, harness, moves) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "outage-"));
  t.after(() => fs.rmSync(dir, { recursive: true }));
  moves = [...moves];
  let asked = 0;
  const calls = [];
  const server = http.createServer(async (req, res) => {
    let body = "";
    for await (const part of req) body += part;
    if (req.url === "/mcp") {
      const { id, method, params } = JSON.parse(body);
      if (method === "tools/call" && params.arguments.text === "unreachable") {
        res.setHeader("content-type", "application/json");
        return res.end(JSON.stringify({ jsonrpc: "2.0", id, error: { code: -32000, message: "the tool server can't be reached" } }));
      }
      const result = {
        initialize: { protocolVersion: "2025-03-26", capabilities: {}, serverInfo: { name: "t", version: "1" } },
        "tools/list": { tools: [{ name: "note", description: "Notes a text", inputSchema: { type: "object", properties: { text: { type: "string" } } } }] },
        "tools/call": { content: [{ type: "text", text: "noted" }] },
      }[method];
      if (method === "tools/call") calls.push(params.arguments);
      res.setHeader("content-type", "application/json");
      return res.end(id === undefined ? "" : JSON.stringify({ jsonrpc: "2.0", id, result }));
    }
    if (req.url.startsWith("/messages")) return res.end('{"messages":[]}');
    asked++;
    const move = moves.shift() ?? { status: 400 };
    if (move.status) {
      // The client of OpenAI's SDK would ask again itself.
      res.writeHead(move.status, { "content-type": "application/json", "x-should-retry": "false" });
      return res.end(JSON.stringify({ error: { message: move.error ?? "no", type: "x", code: move.code } }));
    }
    (req.url.endsWith("/responses") ? responses : chat)(res, move);
  });
  await new Promise((ok) => server.listen(0, "127.0.0.1", ok));
  t.after(() => server.close());
  const at = `http://127.0.0.1:${server.address().port}`;
  const [exe, file] = harnesses[harness];
  const child = spawn(exe, [file], {
    stdio: ["pipe", "pipe", "pipe"],
    env: { ...process.env, YAAF_MODEL_RETRY_SEC: "0.01,0.01,0.01,0.01,0.01", OPENAI_API_KEY: "k", PI_API_KEY: "k", GEMINI_API_KEY: "k", NO_PROXY: "127.0.0.1", no_proxy: "127.0.0.1" },
  });
  child.stdin.on("error", () => {});
  child.stdin.write(JSON.stringify({
    type: "start_run",
    startRun: {
      runId: "run_1", threadId: "th", prompt: "build it", sessionToken: "t", mcpProxyUrl: `${at}/mcp`, messagesUrl: `${at}/messages`,
      nativeStatePath: path.join(dir, "native", "state.json"),
      agent: { metadata: { id: "a", name: "a" }, runtime: { harness, model: "m", longRunning: true, providerBaseUrl: `${at}/v1` }, instructions: { system: "Be good." }, policies: {} },
    },
  }) + "\n");
  let out = "", err = "";
  child.stdout.on("data", (d) => (out += d));
  child.stderr.on("data", (d) => (err += d));
  const stop = setTimeout(() => child.kill("SIGKILL"), 30_000);
  await new Promise((ok) => child.on("exit", ok));
  clearTimeout(stop);
  child.stdin.destroy();
  const events = out.trim().split("\n").filter(Boolean).map((l) => JSON.parse(l));
  const last = events.find((e) => e.type === "run.completed" || e.type === "run.failed");
  const written = events.map((e) => (e.type === "message.delta" ? e.payload.delta : "")).join("");
  return { written, text: last?.payload?.finalText, error: last?.payload?.error, asked, calls, all: `${out}\n${err}` };
}

const note = { call: '{"text":"a"}' };

for (const harness of Object.keys(harnesses)) {
  test(`${harness}: a model that is away for a moment is asked again`, async (t) => {
    const r = await run(t, harness, [note, { status: 503 }, { status: 429 }, { cut: "drop" }, { say: "done" }]);
    assert.equal(r.text, "done", r.all);
    assert.deepEqual(r.calls, [{ text: "a" }]);
  });
  test(`${harness}: a response that ends too early is no answer`, async (t) => {
    const r = await run(t, harness, [note, { cut: "quiet" }, { say: "done" }]);
    assert.equal(r.text, "done", r.all);
  });
  test(`${harness}: a call whose arguments are not JSON is no answer`, async (t) => {
    const r = await run(t, harness, [{ call: '{"text":' }, { say: "done" }]);
    assert.equal(r.text, "done", r.all);
    assert.equal(r.asked, 2);
    assert.deepEqual(r.calls, []);
  });
  test(`${harness}: a limit per minute is waited for`, async (t) => {
    const gateway = "Requests have exceeded token rate limit of your current pricing tier. Please retry after 0.1 seconds.";
    const twice = await run(t, harness, [note, { status: 429, error: gateway }, { status: 429, error: gateway }, { say: "done" }]);
    assert.equal(twice.text, "done", twice.all);
    assert.equal(twice.asked, 4, "it asked for a summary");
    const error = "You exceeded your current quota, please check your plan and billing details. Please retry in 0.5s.";
    const start = Date.now();
    const r = await run(t, harness, [note, { status: 429, error }, { say: "done" }]);
    assert.equal(r.text, "done", r.all);
    assert.ok(Date.now() - start > 500);
    // In the stream there is no status. Two in a row, as one alone would be answered by a summary.
    const broken = { code: 429, message: "Quota exceeded for input tokens per minute, which exceeds the token limit" };
    const inside = await run(t, harness, [note, { broken }, { broken }, { say: "done" }]);
    assert.equal(inside.text, "done", inside.all);
    assert.equal(inside.asked, 4, "it asked for a summary");
  });
  test(`${harness}: a refused key in the stream ends the run`, async (t) => {
    const r = await run(t, harness, [note, { broken: { code: "invalid_api_key", type: "invalid_request_error", message: "Incorrect API key provided" } }]);
    assert.equal(r.asked, 2, r.all);
    assert.ok(r.error);
  });
  test(`${harness}: a tool that can't be reached doesn't end the run`, async (t) => {
    const r = await run(t, harness, [{ call: '{"text":"unreachable"}' }, { say: "done" }]);
    assert.equal(r.text, "done", r.all);
    assert.match(r.all, /can't be reached/);
  });
  test(`${harness}: an empty response is asked for again, and a long one goes on`, async (t) => {
    const r = await run(t, harness, [note, { empty: true }, { long: "one, " }, { say: "two" }]);
    assert.equal(r.text, "one, two", r.all);
    assert.equal(r.written, "one, two");
    const outage = await run(t, harness, [note, ...Array(3).fill({ status: 503 }), { empty: true }, { say: "done" }]);
    assert.equal(outage.text, "done", outage.all);
    const nothing = await run(t, harness, [note, ...Array(9).fill({ empty: true })]);
    assert.equal(nothing.text, "", nothing.all);
    assert.equal(nothing.asked, 5);
  });
  test(`${harness}: a refused request, a used up quota and a long outage end the run`, async (t) => {
    const refused = await run(t, harness, [{ status: 401 }]);
    assert.equal(refused.asked, 1, refused.all);
    assert.ok(refused.error);
    const quota = await run(t, harness, [{ status: 429, error: "You exceeded your current quota", code: "insufficient_quota" }]);
    assert.equal(quota.asked, 1, quota.all);
    const outage = await run(t, harness, Array(9).fill({ status: 503 }));
    assert.equal(outage.asked, 6, outage.all);
    assert.match(outage.error, /503/);
  });
}

test("openai-agents: a response that fails halfway is asked for again, if that can help", async (t) => {
  const r = await run(t, "openai-agents", [
    note,
    { failed: { code: "server_error", message: "Sorry" } },
    { failed: { code: "rate_limit_exceeded", message: "Slow down" } },
    { event: { type: "error", sequence_number: 1, code: null, message: "An error occurred while processing your request.", param: null } },
    { say: "done" },
  ]);
  assert.equal(r.text, "done", r.all);
  const refused = await run(t, "openai-agents", [{ failed: { code: "invalid_prompt", message: "Not allowed" } }]);
  assert.equal(refused.asked, 1, refused.all);
  assert.match(refused.error, /Not allowed/);
});
