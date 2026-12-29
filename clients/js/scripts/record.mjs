// Records conversations with the end-to-end server's simulated models as test data:
//   go run ./e2e/cmd/e2e-server -addr 127.0.0.1:18080 -repo-root . &
//   node clients/js/scripts/record.mjs http://127.0.0.1:18080
// Check the diff by hand: the expected turns come from the reducer under test.
import { writeFileSync } from "node:fs";
import { reduceEvents } from "../dist/index.js";

const base = process.argv[2];
async function api(path, body) {
  const res = await fetch(base + path, {
    method: body ? "POST" : "GET",
    headers: { "Content-Type": "application/json" },
    body: body && JSON.stringify(body),
  });
  if (!res.ok) throw new Error(`${path}: ${res.status} ${await res.text()}`);
  return res.json();
}

const agent = await api("/v1/agents", {
  metadata: { name: `fixtures-${Date.now()}` },
  instructions: { system: "Help the user." },
  runtime: { harness: "claude-agent-sdk", model: "claude-sonnet-4-6" },
  tools: {
    builtIn: { memory: true, workspace: { enabled: true } },
    appActions: [{ name: "open_record", description: "Open a customer" }],
  },
  policies: { approvals: { requireApprovalFor: ["memory_store"] } },
});

/** Sends each message, answers what the agent asks, and returns the thread's events. */
async function record(messages) {
  const thread = await api("/v1/threads", { agentId: agent.id, endUserId: "fixture" });
  for (const [n, m] of messages.entries()) {
    const { runId } = await api(`/v1/threads/${thread.id}/messages`, {
      messageId: `m${n + 1}`,
      appActions: ["open_record"],
      content: m.text,
      harness: m.harness,
      model: m.model,
    });
    const answered = new Set();
    for (;;) {
      const { events } = await api(`/v1/runs/${runId}/events`);
      if (events.some((e) => e.type === "run.completed" || e.type === "run.failed")) break;
      for (const { type, payload } of events) {
        if (answered.has(payload?.callId)) continue;
        if (type === "interrupt.approval_required") {
          await api(`/v1/runs/${runId}/approvals/${payload.callId}`, m.answer);
          answered.add(payload.callId);
        }
        if (type === "interrupt.action_required") {
          await api(`/v1/runs/${runId}/actions/${payload.callId}`, m.answer);
          answered.add(payload.callId);
        }
      }
      await new Promise((r) => setTimeout(r, 50));
    }
  }
  return (await api(`/v1/threads/${thread.id}/events`)).events;
}

/** Replaces ids and times, so recording again changes only what really changed. */
function stable(events) {
  const ids = new Map();
  const text = JSON.stringify(events).replace(/\b(evt|run|thr|agt|appr|act|call|toolu)_[A-Za-z0-9_-]+/g, (id, kind) => {
    if (!ids.has(id)) ids.set(id, `${kind}_${[...ids.keys()].filter((k) => k.startsWith(`${kind}_`)).length + 1}`);
    return ids.get(id);
  });
  return JSON.parse(text).map((e, i) => ({
    ...e,
    // Paths on the machine that recorded it.
    payload: { ...e.payload, nativeStatePath: undefined, snapshotPath: undefined },
    seq: i + 1,
    timestamp: new Date(Date.UTC(2026, 0, 1) + i * 100).toISOString(),
  }));
}

const claude = {};
const openai = { harness: "openai-agents-sdk", model: "gpt-5.4" };
for (const [name, messages] of Object.entries({
  "reply-and-switch": [{ text: "hello", ...claude }, { text: "hello again", ...openai }],
  "approval-allowed": [{ text: "save memory", answer: { approved: true } }],
  "approval-refused": [{ text: "save memory", answer: { approved: false, reason: "not now" } }],
  "in-app-action": [{ text: "open record", answer: { output: "Opened ACME-7" } }],
  "in-app-action-failed": [{ text: "open record", answer: { output: "no such customer", isError: true } }],
  "file": [{ text: "[Attached workspace files: a.txt, b.txt]\nwrite file" }],
})) {
  const events = stable(await record(messages));
  writeFileSync(new URL(`../fixtures/${name}.json`, import.meta.url), JSON.stringify({ events, turns: reduceEvents(events) }, null, 2) + "\n");
  console.log(name, events.length, "events");
}
