import assert from "node:assert/strict";
import { test } from "node:test";
import { createYaaf } from "../dist/index.js";
import { createYaafServer } from "../dist/server.js";
import { fakeYaaf, jwt, until } from "./helpers.mjs";

function open(t, y, options = {}, session = { baseUrl: y.url, token: jwt("a") }) {
  const yaaf = createYaaf({ session });
  const chat = yaaf.chat({ agentId: "agt_1", ...options });
  t.after(() => chat.destroy());
  return { yaaf, chat, state: () => chat.getSnapshot() };
}

test("a message appears at once, starts a thread and becomes a turn", async (t) => {
  const y = await fakeYaaf(t);
  const { chat, state } = open(t, y);
  assert.equal(state().connection, "idle");
  const sent = chat.send(" hello ");
  assert.deepEqual(state().outgoing.map((o) => [o.text, o.status]), [["hello", "sending"]]);
  assert.equal(state().status, "working");
  const r = await sent;
  assert.deepEqual(r, { ok: true, value: { runId: "run_1" } });
  assert.equal(state().threadId, "thr_1");
  const { messageId } = y.to("/v1/threads/thr_1/messages")[0].body;
  y.send("run.started", { prompt: "hello", messageId });
  y.send("message.delta", { delta: "Hi" });
  y.send("message.delta", { delta: " there" });
  await until(() => state().turns[0]?.assistantText === "Hi there");
  assert.equal(state().outgoing.length, 0);
  assert.equal(state().turns[0].messageId, messageId);
  y.send("run.completed", { finalText: "Hi there" });
  await until(() => state().status === "idle");
});

test("the snapshot keeps its identity until something changes", async (t) => {
  const y = await fakeYaaf(t);
  const { chat, state } = open(t, y, { threadId: "thr_1" });
  y.send("run.started", { prompt: "one" }, "run_1");
  y.send("run.completed", {}, "run_1");
  y.send("run.started", { prompt: "two" }, "run_2");
  await until(() => state().turns.length === 2 && state().connection === "open");
  const before = state();
  assert.equal(chat.getSnapshot(), before);
  y.send("message.delta", { delta: "x" }, "run_2");
  await until(() => state().turns[1].assistantText === "x");
  assert.notEqual(state(), before);
  assert.equal(state().turns[0], before.turns[0], "an unchanged turn is the same object");
  assert.notEqual(state().turns[1], before.turns[1]);
});

test("a lost answer is retried with the same message id", async (t) => {
  const y = await fakeYaaf(t);
  y.replies.push({ match: "POST /v1/threads/thr_1/messages", drop: true });
  const { chat } = open(t, y);
  assert.equal((await chat.send("hi")).ok, true);
  const tries = y.to("/v1/threads/thr_1/messages");
  assert.equal(tries.length, 2);
  assert.equal(tries[0].body.messageId, tries[1].body.messageId);
});

test("a refused message stays as failed and can be sent again", async (t) => {
  const y = await fakeYaaf(t);
  y.replies.push({ match: "POST /v1/threads/thr_1/messages", status: 429, body: { error: "slow down", code: "run_limit", scope: "account" }, headers: { "Retry-After": "42" } });
  const { chat, state } = open(t, y);
  const file = new File(["x"], "a.txt", { type: "text/plain" });
  const options = { files: [file] };
  const r = await chat.send("hi", options);
  assert.equal(r.ok, false);
  assert.deepEqual(state().error, { code: "run_limit", message: "slow down", scope: "account", status: 429, retryAfter: 42 });
  const [m] = state().outgoing;
  assert.equal(m.status, "failed");
  assert.equal(state().status, "idle");
  assert.equal((await chat.retry(m.id)).ok, true);
  assert.equal(state().error, null);
  assert.equal(y.to("/v1/threads/thr_1/attachments").length, 1, "the file is uploaded once");
  assert.equal(y.to("/v1/threads/thr_1/messages")[1].body.content, "[Attached workspace files: a.txt]\nhi");
  assert.equal(y.to("/v1/threads/thr_1/messages")[1].body.messageId, m.id);
  assert.equal(options.files.length, 1, "the app's own options are untouched");
});

test("two first messages share one thread", async (t) => {
  const y = await fakeYaaf(t);
  const { chat } = open(t, y);
  await Promise.all([chat.send("a"), chat.send("b")]);
  assert.equal(y.requests.filter((r) => r.path === "/v1/threads" && r.method === "POST").length, 1);
});

test("a dropped stream resumes after the last event", async (t) => {
  const y = await fakeYaaf(t);
  const seen = [];
  const { state } = open(t, y, { threadId: "thr_1", onEvent: (e) => seen.push(e.seq) });
  y.send("run.started", { prompt: "x" });
  await until(() => state().turns.length === 1);
  y.dropStreams();
  await until(() => state().connection === "reconnecting");
  y.send("message.delta", { delta: "after" });
  await until(() => state().turns[0].assistantText === "after");
  assert.deepEqual(seen, [1, 2]);
  assert.equal(y.to("/v1/threads/thr_1/stream", "GET")[1].query, "?afterSeq=1");
});

test("getSession is called once for many requests and again when a token is refused", async (t) => {
  const y = await fakeYaaf(t);
  let n = 0;
  const yaaf = createYaaf({
    getSession: async () => {
      await new Promise((r) => setTimeout(r, 20));
      return { baseUrl: y.url, token: jwt(++n) };
    },
  });
  const chat = yaaf.chat({ threadId: "thr_1" });
  t.after(() => chat.destroy());
  await Promise.all([yaaf.threads.list(), yaaf.threads.list({ agentId: "agt_1", limit: 5 })]);
  await until(() => chat.getSnapshot().connection === "open");
  assert.equal(n, 1);
  y.refuse.add(y.requests[0].token);
  const [a, b] = await Promise.all([chat.send("one"), chat.send("two")]);
  assert.ok(a.ok && b.ok);
  assert.equal(n, 2);
});

test("a token is renewed before it ends, and a wrong clock doesn't renew on every request", async (t) => {
  const y = await fakeYaaf(t);
  let n = 0;
  const yaaf = createYaaf({ getSession: () => ({ baseUrl: y.url, token: jwt(++n), expiresAt: Date.now() - 1e7 }) });
  await yaaf.threads.list();
  await yaaf.threads.list();
  assert.equal(n, 1);
  t.mock.timers.enable({ apis: ["Date"], now: Date.now() + 6 * 60_000 });
  await yaaf.threads.list();
  assert.equal(n, 2);
});

test("a fixed session that is refused closes the stream after one try, and setSession reopens it", async (t) => {
  const y = await fakeYaaf(t);
  const token = jwt("old");
  y.refuse.add(token);
  const { yaaf, state } = open(t, y, { threadId: "thr_1" }, { baseUrl: y.url, token });
  await until(() => state().connection === "closed");
  assert.equal(state().error.code, "token_invalid");
  await new Promise((r) => setTimeout(r, 100));
  assert.equal(y.to("/v1/threads/thr_1/stream", "GET").length, 1);
  yaaf.setSession({ baseUrl: y.url, token: jwt("new") });
  await until(() => state().connection === "open");
});

test("a failing getSession is reported and tried again", async (t) => {
  const y = await fakeYaaf(t);
  let n = 0;
  const yaaf = createYaaf({
    getSession: () => {
      if (++n <= 2) throw new Error("signed out");
      return { baseUrl: y.url, token: jwt("a") };
    },
  });
  const chat = yaaf.chat({ threadId: "thr_1" });
  t.after(() => chat.destroy());
  await until(() => chat.getSnapshot().error?.code === "session");
  assert.match(chat.getSnapshot().error.message, /signed out/);
  await until(() => chat.getSnapshot().connection === "open");
  assert.equal(chat.getSnapshot().error, null);
});

test("API keys are refused in the browser entry", () => {
  assert.throws(() => createYaaf({ session: { baseUrl: "http://x", token: "yaaf_sk_123" } }), /API keys/);
});

test("approvals are answered on the right run", async (t) => {
  const y = await fakeYaaf(t);
  const { chat, state } = open(t, y, { threadId: "thr_1" });
  y.send("run.started", { prompt: "x" }, "run_7");
  y.send("interrupt.approval_required", { callId: "appr_1", toolName: "github:create", args: { title: "a" } }, "run_7");
  await until(() => state().status === "waiting");
  assert.equal(state().pending.approvals[0].callId, "appr_1");
  assert.ok((await chat.approve("appr_1", { editedArgs: { title: "b" } })).ok);
  assert.deepEqual(y.to("/v1/runs/run_7/approvals/appr_1")[0].body, { approved: true, reason: "", editedArgs: { title: "b" } });
  y.send("interrupt.approval_resolved", { callId: "appr_1", approved: true }, "run_7");
  await until(() => state().status === "working");
  assert.equal(state().pending.approvals.length, 0);
  assert.equal((await chat.reject("nope")).ok, false);
});

test("stop ends the runs that are under way and keeps what was written", async (t) => {
  const y = await fakeYaaf(t);
  const { chat, state } = open(t, y, { threadId: "thr_1" });
  assert.ok((await chat.stop()).ok, "nothing to stop is fine");
  assert.equal(y.to("/v1/runs/run_7/cancel").length, 0);
  y.send("run.started", { prompt: "x" }, "run_7");
  y.send("message.delta", { delta: "So far" }, "run_7");
  await until(() => state().status === "working");
  assert.ok((await chat.stop()).ok);
  assert.equal(y.to("/v1/runs/run_7/cancel").length, 1);
  y.send("run.cancelled", { finalText: "So far" }, "run_7");
  await until(() => state().status === "idle");
  const [turn] = state().turns;
  assert.deepEqual([turn.status, turn.assistantText, turn.error], ["cancelled", "So far", undefined]);
  await chat.stop();
  assert.equal(y.to("/v1/runs/run_7/cancel").length, 1, "a stopped run is not stopped again");
});

test("stop also ends a message that waits behind the run under way", async (t) => {
  const y = await fakeYaaf(t);
  const { chat, state } = open(t, y, { threadId: "thr_1" });
  const first = await startRun(y, chat, "one");
  await until(() => state().status === "working");
  // Accepted by the server, but its run has not started: it is still in `outgoing`.
  const { value } = await chat.send("two");
  assert.notEqual(value.runId, first);
  assert.equal(state().outgoing.length, 1);
  assert.ok((await chat.stop()).ok);
  assert.equal(y.to(`/v1/runs/${first}/cancel`).length, 1);
  assert.equal(y.to(`/v1/runs/${value.runId}/cancel`).length, 1, "the waiting message would have started next");
});

test("stop reaches a message that is still being sent", async (t) => {
  const y = await fakeYaaf(t);
  const { chat, state } = open(t, y, { threadId: "thr_1" });
  const sending = chat.send("go");
  assert.equal(state().outgoing[0].status, "sending");
  assert.ok((await chat.stop()).ok);
  const { value } = await sending;
  await until(() => y.to(`/v1/runs/${value.runId}/cancel`).length === 1);
  // Only that message: the next one runs.
  const next = await chat.send("again");
  await new Promise((r) => setTimeout(r, 50));
  assert.equal(y.to(`/v1/runs/${next.value.runId}/cancel`).length, 0);
});

test("a message that was stopped while sending and then failed runs when it is retried", async (t) => {
  const y = await fakeYaaf(t);
  const { chat, state } = open(t, y, { threadId: "thr_1" });
  y.replies.push({ match: "POST /v1/threads/thr_1/messages", status: 400, body: { error: "no" } });
  const sending = chat.send("go");
  assert.ok((await chat.stop()).ok);
  assert.equal((await sending).ok, false);
  const [failed] = state().outgoing;
  assert.equal(failed.status, "failed");
  const { value } = await chat.retry(failed.id);
  await new Promise((r) => setTimeout(r, 50));
  assert.equal(y.to(`/v1/runs/${value.runId}/cancel`).length, 0, "the retry is a new send");
});

test("a stop still reaches a run whose send lost its answer", async (t) => {
  const y = await fakeYaaf(t);
  const { chat, state } = open(t, y, { threadId: "thr_1" });
  y.replies.push({ match: "POST /v1/threads/thr_1/messages", status: 400, body: { error: "lost" } });
  const sending = chat.send("go");
  assert.ok((await chat.stop()).ok);
  assert.equal((await sending).ok, false);
  const [failed] = state().outgoing;
  // yaaf had started it all the same.
  y.send("run.started", { prompt: "go", messageId: failed.id }, "run_9");
  await until(() => y.to("/v1/runs/run_9/cancel").length === 1);
});

test("a late stop is tried again, and shows its error if it can't be done", async (t) => {
  const y = await fakeYaaf(t);
  const { chat, state } = open(t, y, { threadId: "thr_1" });
  y.replies.push({ match: "POST /v1/runs/run_1/cancel", status: 503, body: { error: "busy", code: "busy" }, headers: { "Retry-After": "0" } });
  const sending = chat.send("go");
  assert.ok((await chat.stop()).ok);
  await sending;
  await until(() => y.to("/v1/runs/run_1/cancel").length === 2);
  assert.equal(state().error, null);

  y.replies.push({ match: "POST /v1/runs/run_2/cancel", status: 403, body: { error: "not yours" } });
  const second = chat.send("again");
  assert.ok((await chat.stop()).ok);
  await second;
  await until(() => state().error?.status === 403);
});

async function startRun(y, chat, text = "go") {
  const { value } = await chat.send(text);
  const { messageId } = y.to("/v1/threads/thr_1/messages").at(-1).body;
  y.send("run.started", { prompt: text, messageId }, value.runId);
  return value.runId;
}
const ask = (y, run, callId, name = "open", args = { id: 7 }) =>
  y.send("interrupt.action_required", { callId, name, toolName: `app:${name}`, args, timeoutSec: 60 }, run);

test("an in-app action runs once and its result goes back", async (t) => {
  const y = await fakeYaaf(t);
  const calls = [];
  const { chat } = open(t, y, {
    actions: {
      open: (args, ctx) => {
        calls.push([args, ctx.callId]);
        return { opened: args.id };
      },
      boom: () => {
        throw new Error("no such page");
      },
    },
  });
  const run = await startRun(y, chat);
  assert.deepEqual(y.to("/v1/threads/thr_1/messages")[0].body.appActions, ["open", "boom"]);
  ask(y, run, "act_1");
  await until(() => y.to(`/v1/runs/${run}/actions/act_1`).length);
  assert.deepEqual(y.to(`/v1/runs/${run}/actions/act_1`)[0].body, { output: { opened: 7 }, isError: false });
  y.dropStreams(); // the replay must not run it again
  y.send("message.delta", { delta: "x" }, run);
  await until(() => chat.getSnapshot().turns[0].assistantText === "x");
  assert.deepEqual(calls, [[{ id: 7 }, "act_1"]]);

  ask(y, run, "act_2", "boom");
  await until(() => y.to(`/v1/runs/${run}/actions/act_2`).length);
  assert.deepEqual(y.to(`/v1/runs/${run}/actions/act_2`)[0].body, { output: "no such page", isError: true });
});

test("another tab doesn't run the action, but can when the app says so", async (t) => {
  const y = await fakeYaaf(t);
  let calls = 0;
  const { chat, state } = open(t, y, { threadId: "thr_1", actions: { open: () => ++calls } });
  y.send("run.started", { prompt: "x", messageId: "someone-else" });
  ask(y, "run_1", "act_1");
  ask(y, "run_1", "act_2", "toString");
  await until(() => state().pending.actions.length === 2);
  await new Promise((r) => setTimeout(r, 120));
  assert.equal(calls, 0);
  assert.ok((await chat.runAction("act_1")).ok);
  assert.equal(calls, 1);
  assert.equal((await chat.runAction("act_2")).ok, false, "only the app's own functions");
  assert.ok((await chat.resolveAction("act_2", "by hand")).ok);
});

test("an action that is already answered in the replay doesn't run", async (t) => {
  const y = await fakeYaaf(t);
  let calls = 0;
  const { chat, state } = open(t, y, { actions: { open: () => ++calls } });
  const run = await startRun(y, chat);
  await until(() => state().turns.length === 1);
  y.dropStreams();
  ask(y, run, "act_1");
  y.send("interrupt.action_resolved", { callId: "act_1", name: "open", isError: true }, run);
  await until(() => state().turns[0].actions[0]?.resolved === "failed");
  await new Promise((r) => setTimeout(r, 120));
  assert.equal(calls, 0);
});

test("an action is told when yaaf stops waiting", async (t) => {
  const y = await fakeYaaf(t);
  let signal;
  const { chat } = open(t, y, {
    actions: {
      open: (_, ctx) => {
        signal = ctx.signal;
        return new Promise((r) => ctx.signal.addEventListener("abort", r));
      },
    },
  });
  const run = await startRun(y, chat);
  ask(y, run, "act_1");
  await until(() => signal);
  y.send("interrupt.action_resolved", { callId: "act_1", isError: true, reason: "timeout" }, run);
  await until(() => signal.aborted);
  await new Promise((r) => setTimeout(r, 30));
  assert.equal(y.to(`/v1/runs/${run}/actions/act_1`).length, 0);
});

test("destroy closes the stream and stops all changes", async (t) => {
  const y = await fakeYaaf(t);
  const { chat, state } = open(t, y, { threadId: "thr_1" });
  await until(() => state().connection === "open");
  let changes = 0;
  chat.subscribe(() => changes++);
  chat.destroy();
  await until(() => y.streams.size === 0);
  assert.equal(changes, 0);
});

test("an error in a listener doesn't stop the chat", async (t) => {
  const y = await fakeYaaf(t);
  const { chat, state } = open(t, y, { threadId: "thr_1" });
  const thrown = [];
  const handlers = process.listeners("uncaughtException");
  process.removeAllListeners("uncaughtException");
  process.on("uncaughtException", (e) => thrown.push(e.message));
  t.after(() => {
    process.removeAllListeners("uncaughtException");
    for (const h of handlers) process.on("uncaughtException", h);
  });
  const off = chat.subscribe((s) => {
    if (s.turns.length) throw new Error("mine");
  });
  y.send("run.started", { prompt: "x" });
  await until(() => thrown.length);
  off();
  y.send("message.delta", { delta: "still here" });
  await until(() => state().turns[0].assistantText === "still here");
  assert.equal(thrown[0], "mine");
  assert.equal(y.to("/v1/threads/thr_1/stream", "GET").length, 1);
});

test("the server entry makes a session with the API key", async (t) => {
  const y = await fakeYaaf(t);
  const server = createYaafServer({ baseUrl: `${y.url}/`, apiKey: "key", publicUrl: "https://yaaf.example/" });
  const s = await server.createSession({ endUserId: "ann", agentIds: ["agt_1"] });
  assert.equal(s.baseUrl, "https://yaaf.example");
  assert.ok(Math.abs(Date.parse(s.expiresAt) - Date.now() - 3600_000) < 5000);
  assert.deepEqual(y.requests[0].body, { endUserId: "ann", agentIds: ["agt_1"] });
  await server.createSession({ endUserId: "ann", accountId: "globex", agentIds: ["agt_1"] });
  assert.deepEqual(y.requests[1].body, { endUserId: "ann", accountId: "globex", agentIds: ["agt_1"] });
  await assert.rejects(server.createSession({ endUserId: "ann", accountId: "", agentIds: ["a"] }));
  await assert.rejects(server.createSession({ endUserId: "", agentIds: ["a"] }));
  await assert.rejects(server.createSession({ endUserId: "ann", agentIds: [] }));
  y.replies.push({ match: "POST /v1/auth/end-user-token", status: 403, body: { error: "no" } });
  await assert.rejects(server.createSession({ endUserId: "ann", agentIds: ["a"] }), { status: 403, message: "no" });
});

test("the server entry starts, reads and stops a run", async (t) => {
  const y = await fakeYaaf(t);
  const server = createYaafServer({ baseUrl: y.url, apiKey: "key" });
  y.replies.push({ match: "POST /v1/agents/agt_1/runs", status: 202, body: { id: "run_9", status: "running" } });
  const run = await server.createRun("agt_1", { prompt: "Summarize", environment: "prod", endUserId: "ann" });
  assert.equal(run.id, "run_9");
  const [started] = y.to("/v1/agents/agt_1/runs");
  assert.deepEqual(started.body, { prompt: "Summarize", environment: "prod", endUserId: "ann" });
  assert.equal(started.headers["x-yaaf-api-key"], "key");
  y.replies.push({ match: "GET /v1/runs/run_9", status: 200, body: { id: "run_9", status: "completed", finalText: "Done" } });
  assert.equal((await server.getRun("run_9")).finalText, "Done");
  y.replies.push({ match: "POST /v1/runs/run_9/cancel", status: 202, body: { id: "run_9", status: "running" } });
  assert.equal((await server.cancelRun("run_9")).status, "running");
  await assert.rejects(server.createRun("agt_1", { prompt: " " }));
  y.replies.push({ match: "GET /v1/runs/nope", status: 404, body: { error: "run not found" } });
  await assert.rejects(server.getRun("nope"), { status: 404 });
});

test("a bad answer from getSession is reported, and the next one is used", async (t) => {
  const y = await fakeYaaf(t);
  let calls = 0;
  const yaaf = createYaaf({ getSession: () => (++calls === 1 ? { error: "sign in" } : { baseUrl: y.url, token: jwt("a") }) });
  const chat = yaaf.chat({ threadId: "thr_1" });
  t.after(() => chat.destroy());
  await until(() => chat.getSnapshot().error?.code === "session", "the error");
  await until(() => chat.getSnapshot().connection === "open", "a connection");
  assert.equal(chat.getSnapshot().error, null);
});

test("a session without a token is asked for once", async (t) => {
  const y = await fakeYaaf(t);
  let calls = 0;
  const yaaf = createYaaf({ getSession: () => (calls++, { baseUrl: y.url }) });
  const chat = yaaf.chat({ agentId: "agt_1" });
  t.after(() => chat.destroy());
  for (const m of ["one", "two", "three"]) assert.equal((await chat.send(m)).ok, true);
  assert.equal(calls, 1);
});

test("a message whose run ends before it starts becomes a failed turn", async (t) => {
  const y = await fakeYaaf(t);
  const { chat, state } = open(t, y);
  await chat.send("hello");
  await until(() => y.streams.size);
  y.send("run.failed", { error: "the server stopped" });
  await until(() => state().turns.length === 1);
  assert.equal(state().outgoing.length, 0);
  assert.equal(state().status, "idle");
  assert.equal(state().turns[0].userText, "hello");
  assert.equal(state().turns[0].status, "failed");
});

test("sending after a refused connection opens it again and clears its error", async (t) => {
  const y = await fakeYaaf(t);
  const old = jwt("old");
  y.refuse.add(old);
  let token = old;
  const yaaf = createYaaf({ getSession: () => ({ baseUrl: y.url, token }) });
  const chat = yaaf.chat({ threadId: "thr_1" });
  t.after(() => chat.destroy());
  const state = () => chat.getSnapshot();
  await until(() => state().connection === "closed");
  assert.equal(state().error.code, "token_invalid");
  chat.reconnect();
  token = jwt("new");
  await until(() => state().connection === "open", "the new token");
  assert.equal(state().error, null, "the error is over");

  y.refuse.add(token);
  y.dropStreams();
  await until(() => state().connection === "closed");
  token = jwt("newer");
  assert.equal((await chat.send("hi")).ok, true);
  await until(() => state().connection === "open", "the stream after a message");
});

async function withAction(t, handler) {
  const y = await fakeYaaf(t);
  const { chat, state } = open(t, y, { actions: { go: handler } });
  await chat.send("hi");
  await until(() => y.streams.size);
  y.send("run.started", { prompt: "hi" });
  y.send("interrupt.action_required", { callId: "act_1", name: "go", args: {} });
  return { y, chat, state, results: () => y.to("/v1/runs/run_1/actions/act_1").map((r) => r.body) };
}

test("the agent hears about a result that can't be sent", async (t) => {
  const { results } = await withAction(t, () => ({ big: 1n }));
  await until(() => results().length === 1);
  assert.equal(results()[0].isError, true);
  assert.match(results()[0].output, /BigInt/);
});

test("a refused result is replaced with the reason", async (t) => {
  const { y, results } = await withAction(t, async () => {
    y.replies.push({ match: "POST /v1/runs/run_1/actions/act_1", status: 400, body: { error: "too large" } });
    return "x";
  });
  await until(() => results().length === 2);
  assert.deepEqual(results()[1], { output: "too large", isError: true });
});

test("a result that didn't get through is sent again without running the action again", async (t) => {
  let ran = 0;
  let y;
  const a = await withAction(t, async () => {
    ran++;
    y.replies.push({ match: "POST /v1/runs/run_1/actions/act_1", status: 500, body: { error: "oops" } });
    return "done";
  }).then((x) => ((y = x.y), x));
  await until(() => a.results().length === 1 && a.state().error);
  assert.equal((await a.chat.runAction("act_1")).ok, true);
  assert.deepEqual([ran, a.results().length, a.results()[1].output], [1, 2, "done"]);
});

test("an action is told when its run ends", async (t) => {
  let signal;
  const { y } = await withAction(t, (_, ctx) => ((signal = ctx.signal), new Promise(() => {})));
  await until(() => signal);
  assert.equal(signal.aborted, false);
  y.send("run.failed", { error: "stopped" });
  await until(() => signal.aborted);
});

test("a first message survives a dropped connection", async (t) => {
  const y = await fakeYaaf(t);
  y.replies.push({ match: "POST /v1/threads", drop: true });
  const { chat } = open(t, y);
  assert.equal((await chat.send("hi")).ok, true);
});

test("messages arrive in the order they were sent", async (t) => {
  const y = await fakeYaaf(t);
  y.replies.push({ match: "POST /v1/threads/thr_1/messages", drop: true });
  const { chat } = open(t, y);
  await Promise.all([chat.send("first"), chat.send("second")]);
  assert.deepEqual(y.to("/v1/threads/thr_1/messages").map((r) => r.body.content), ["first", "first", "second"]);
});

test("what was sent before destroy still arrives in one thread, and nothing starts after", async (t) => {
  const y = await fakeYaaf(t);
  const { chat } = open(t, y);
  const sent = [chat.send("with a file", { files: [new File(["x"], "a.txt")] }), chat.send("and this")];
  chat.destroy();
  for (const r of await Promise.all(sent)) assert.equal(r.ok, true);
  assert.equal(y.to("/v1/threads").filter((r) => r.path === "/v1/threads").length, 1);
  const before = y.requests.length;
  for (const r of [await chat.send("late"), await chat.upload(new File(["x"], "b.txt")), await chat.approve("c")]) {
    assert.equal(r.error.code, "closed");
  }
  chat.reconnect();
  await new Promise((r) => setTimeout(r, 50));
  assert.equal(y.requests.length, before);
});

test("events survive CRLF line ends and any split into chunks", async (t) => {
  const events = ["é", "👋"].map((delta, i) => ({ id: `e${i}`, seq: i + 1, runId: "run_1", threadId: "thr_1", type: "message.delta", timestamp: "", payload: { delta } }));
  const bytes = new TextEncoder().encode(events.map((e) => `id: ${e.seq}\r\ndata: ${JSON.stringify(e)}\r\n\r\n`).join(""));
  const doFetch = async (url) =>
    url.endsWith("/stream")
      ? new Response(new ReadableStream({ start: (c) => bytes.forEach((b) => c.enqueue(new Uint8Array([b]))) }))
      : Response.json({});
  const chat = createYaaf({ session: { baseUrl: "http://x" }, fetch: doFetch }).chat({ threadId: "thr_1" });
  t.after(() => chat.destroy());
  await until(() => chat.getSnapshot().turns[0]?.assistantText === "é👋");
});

test("a request that hangs doesn't hold up the messages after it", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const tick = async () => { for (let i = 0; i < 20; i++) await Promise.resolve(); };
  const posts = [];
  let push;
  const doFetch = async (url, init) => {
    if (url.endsWith("/stream")) return new Response(new ReadableStream({ start: (c) => (push = (e) => c.enqueue(new TextEncoder().encode(`data: ${JSON.stringify(e)}\n\n`))) }));
    if (!url.endsWith("/messages")) return Response.json({});
    posts.push(JSON.parse(init.body));
    return posts.length < 3 ? new Promise(() => {}) : Response.json({ runId: `run_${posts.length}` });
  };
  const chat = createYaaf({ session: { baseUrl: "http://x" }, fetch: doFetch }).chat({ threadId: "thr_1" });
  t.after(() => chat.destroy());
  const settle = async (ok) => { for (let i = 0; i < 200 && !ok(); i++) { await tick(); await new Promise((r) => setImmediate(r)); } assert.ok(ok()); };
  void chat.send("one");
  const two = chat.send("two");
  await settle(() => posts.length === 1 && push);
  // The stream shows the first one: the second need not wait for the answer.
  push({ id: "e1", seq: 1, runId: "run_1", threadId: "thr_1", type: "run.started", timestamp: "", payload: { prompt: "one", messageId: posts[0].messageId } });
  await settle(() => posts.length === 2);
  // Nothing shows the second one: after the time limit it is sent again.
  t.mock.timers.tick(30_000);
  await settle(() => true);
  await tick();
  t.mock.timers.tick(5_000);
  await settle(() => posts.some((p, i) => i > 1 && p.messageId === posts[1].messageId));
  assert.equal((await two).ok, true);
});
