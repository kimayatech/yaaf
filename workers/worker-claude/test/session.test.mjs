// Unit tests for what a Claude session is told of its thread. Run after building the workers.
import { test } from "node:test";
import assert from "node:assert/strict";
import { sessionHandoff } from "../dist/session.js";

const handoff = (...texts) => ({ fromHarness: "claude-agent-sdk", messages: texts.map((content) => ({ role: "user", content })) });

test("a new session gets the thread's messages", () => {
  assert.deepEqual(sessionHandoff(false, null, handoff("a")), handoff("a"));
  assert.deepEqual(sessionHandoff(false, { sessionId: "s", startedWith: null }, handoff("a")), handoff("a"));
  assert.equal(sessionHandoff(false, null, undefined), null);
});

test("a resumed session gets only what came before it", () => {
  assert.equal(sessionHandoff(true, { sessionId: "s", startedWith: null }, handoff("a", "b")), null);
  assert.deepEqual(sessionHandoff(true, { sessionId: "s", startedWith: handoff("a") }, handoff("a", "b", "c")), handoff("a"));
});

test("state from an older version doesn't say", () => {
  assert.equal(sessionHandoff(true, { sessionId: "s" }, handoff("a")), undefined);
});
