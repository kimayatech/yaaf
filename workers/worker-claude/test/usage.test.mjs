import assert from "node:assert/strict";
import test from "node:test";
import { WorkerEmitter } from "@yaaf-ai/worker-sdk";

function capture(t) {
  const seen = [];
  const write = process.stdout.write.bind(process.stdout);
  process.stdout.write = (chunk, ...rest) => {
    const text = String(chunk);
    if (text.includes('"usage.metrics"')) {
      for (const line of text.split("\n").filter(Boolean)) seen.push(JSON.parse(line).payload);
      return true;
    }
    return write(chunk, ...rest);
  };
  t.after(() => (process.stdout.write = write));
  return seen;
}
const cmd = { runId: "run_1", threadId: "thr_1", agent: { metadata: { id: "agt_1" }, runtime: { harness: "claude-agent-sdk", model: "m" } } };
const counts = (p) => [p.inputTokens, p.outputTokens, p.cacheReadTokens ?? 0, p.cacheWriteTokens ?? 0];

// The control plane adds usage events up, so a run that is stopped after some model calls
// has those calls counted, and a run that finishes is not counted twice.
test("usage is reported as the run goes and adds up to the run's total", (t) => {
  const seen = capture(t);
  const e = new WorkerEmitter(cmd);
  e.usageSoFar(0, 0);
  assert.equal(seen.length, 0, "nothing to report yet");
  e.usageSoFar(100, 20, 40);
  e.usageSoFar(100, 20, 40);
  e.usageSoFar(250, 45, 40, 10);
  assert.deepEqual(seen.map(counts), [[100, 20, 40, 0], [150, 25, 0, 10]]);
  e.usage(260, 50, 40, 10);
  assert.deepEqual(counts(seen[2]), [10, 5, 0, 0]);
  assert.deepEqual(seen.map(counts).reduce((a, b) => a.map((n, i) => n + b[i])), [260, 50, 40, 10]);
  e.usage(260, 50, 40, 10);
  assert.equal(seen.length, 3, "nothing new is not reported again");
});

test("a finished run has one usage event even with no tokens, and a lower total adds nothing", (t) => {
  const seen = capture(t);
  new WorkerEmitter(cmd).usage(0, 0);
  assert.deepEqual(seen.map(counts), [[0, 0, 0, 0]]);
  const e = new WorkerEmitter(cmd);
  e.usageSoFar(50, 9);
  e.usage(40, 9);
  assert.deepEqual(seen.slice(1).map(counts), [[50, 9, 0, 0]]);
});
