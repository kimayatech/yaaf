import assert from "node:assert/strict";
import { readFileSync, readdirSync } from "node:fs";
import { test } from "node:test";
import { reduceEvents } from "../dist/index.js";

const dir = new URL("../fixtures/", import.meta.url);
const plain = (v) => JSON.parse(JSON.stringify(v));

for (const name of readdirSync(dir)) {
  test(`recorded conversation: ${name}`, () => {
    const { events, turns } = JSON.parse(readFileSync(new URL(name, dir), "utf8"));
    assert.deepEqual(plain(reduceEvents(events)), turns);
  });
}

const ev = (type, payload = {}, runId = "r") => ({ id: "", seq: 1, runId, threadId: "t", type, timestamp: "2026-01-01T00:00:00Z", payload });

test("an unknown event changes nothing", () => {
  const turns = reduceEvents([ev("run.started", { prompt: "x" })]);
  assert.deepEqual(reduceEvents([ev("run.started", { prompt: "x" }), ev("something.new", { a: 1 })]), turns);
});

test("account sign-in, usage, policy notices and a failure", () => {
  const [t] = reduceEvents([
    ev("run.started", { prompt: "x" }),
    ev("interrupt.auth_required", { provider: "github", connectUrl: "https://a", scopes: ["repo"] }),
    ev("interrupt.auth_resolved", { provider: "github" }),
    ev("usage.metrics", { inputTokens: 1, outputTokens: 2 }),
    ev("usage.metrics", { inputTokens: 10, outputTokens: 20 }),
    ev("policy.blocked", { toolName: "a:b" }),
    ev("run.failed", { error: "bad", hint: "Try later" }),
  ]);
  assert.equal(t.authRequests[0].resolved, true);
  assert.deepEqual(t.usage, { inputTokens: 11, outputTokens: 22 });
  assert.equal(t.policyNotices[0].type, "blocked");
  assert.deepEqual([t.status, t.error, t.errorHint], ["failed", "bad", "Try later"]);
});
