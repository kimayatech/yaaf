// Unit tests for when a thread's Claude session goes on. Run after building the workers.
import { test } from "node:test";
import assert from "node:assert/strict";
import { planSession } from "../dist/session.js";

// A thread as the control plane keeps it, and turns of the Claude worker in it.
function thread() {
  const messages = [];
  let state = null;
  let sessions = 0;
  // What each session holds, apart from what it was told when it began.
  const held = {};
  return {
    messages,
    add: (...texts) => messages.push(...texts),
    oldState: () => (state = { sessionId: state.sessionId, lastModel: "m" }),
    turn(prompt, { fails = false, reply = "re " + prompt, sends = true } = {}) {
      const handoff =
        sends && messages.length > 0
          ? { messages: messages.map((content) => ({ role: "user", content })), total: messages.length }
          : undefined;
      const plan = planSession(state, handoff, true);
      const id = plan.resume ?? `s${++sessions}`;
      held[id] ??= [];
      const knows = [...(plan.handoff?.messages ?? []).map((m) => m.content), ...held[id]];
      const before = [...messages];
      messages.push(prompt);
      held[id].push(prompt);
      if (!fails) {
        if (reply) {
          messages.push(reply);
          held[id].push(reply);
        }
        // Through JSON, as it is saved.
        state = JSON.parse(JSON.stringify(plan.next(id, "m", Boolean(reply))));
      }
      return { knows, before, session: id };
    },
  };
}

const knowsAllOnce = ({ knows, before }) => assert.deepEqual(knows, before);

test("a thread keeps its session", () => {
  const t = thread();
  for (const p of ["a", "b", "c"]) {
    const turn = t.turn(p);
    knowsAllOnce(turn);
    assert.equal(turn.session, "s1");
  }
});

test("a session begun after another harness keeps what it was told", () => {
  const t = thread();
  t.add("x", "re x");
  for (const p of ["a", "b", "c"]) {
    const turn = t.turn(p);
    knowsAllOnce(turn);
    assert.equal(turn.session, "s1");
  }
});

test("messages the session missed start a new one", () => {
  const t = thread();
  t.turn("a");
  t.add("failed before the worker started");
  knowsAllOnce(t.turn("b"));
  t.turn("c", { fails: true });
  knowsAllOnce(t.turn("d"));
  t.add("y", "re y"); // another harness
  knowsAllOnce(t.turn("e"));
  t.turn("f", { reply: "" });
  const last = t.turn("g");
  knowsAllOnce(last);
  assert.equal(last.session, "s4");
});

test("state from an older version starts a new session", () => {
  const t = thread();
  t.turn("a");
  t.oldState();
  const turn = t.turn("b");
  knowsAllOnce(turn);
  assert.equal(turn.session, "s2");
});

test("a control plane that sends no messages still resumes, and once it does, nothing is missed", () => {
  const t = thread();
  t.turn("a", { sends: false });
  t.add("failed");
  assert.equal(t.turn("b", { sends: false }).session, "s1");
  knowsAllOnce(t.turn("c"));
});

test("a lost transcript starts a new session", () => {
  assert.equal(planSession({ sessionId: "s", seen: 2, startedWith: null }, { messages: [], total: 2 }, false).resume, undefined);
});

test("a session goes on only in the folder it worked in", () => {
  const handoff = { messages: [{ role: "user", content: "a" }], total: 2 };
  const resumed = (cwd, now) => planSession({ sessionId: "s", seen: 2, cwd }, handoff, true, now).resume;
  assert.equal(resumed("/workspace", "/workspace"), "s");
  assert.equal(resumed("/data/t/files", "/workspace"), undefined);
  // States from before the folder was saved are the process driver's.
  assert.equal(resumed(undefined, "/data/t/files"), "s");
  assert.equal(resumed(undefined, "/workspace"), undefined);
  assert.equal(planSession(null, handoff, false, "/workspace").next("s", "m", true).cwd, "/workspace");
});

test("an interrupted run goes on in its session, and only that run", () => {
  const handoff = { messages: [{ role: "user", content: "a" }], total: 1 };
  const state = { ...planSession(null, handoff, false).next("s1", "m", false, 2), runId: "r1" };
  const same = planSession(state, handoff, true, undefined, "r1");
  assert.equal(same.interrupted, true);
  assert.equal(same.resume, "s1");
  // Its transcript was lost: a new session, which must hear that the run was interrupted.
  const lost = planSession(state, handoff, false, undefined, "r1");
  assert.equal(lost.interrupted, true);
  assert.equal(lost.resume, undefined);
  // The next run finds the prompt and the two messages, but no answer.
  const next = planSession(state, { messages: [], total: 4 }, true, undefined, "r2");
  assert.equal(next.interrupted, false);
  assert.equal(next.resume, "s1");
});
