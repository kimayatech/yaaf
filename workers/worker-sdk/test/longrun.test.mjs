import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import { tooLong } from "../dist/index.js";

// A run ends its process, and reads its input, so each one gets a process of its own.
const worker = `
import fs from "node:fs";
import { runLong } from ${JSON.stringify(new URL("../dist/index.js", import.meta.url).href)};
const { cmd, script, read, kill } = JSON.parse(process.env.TEST);
const log = (entry) => fs.appendFileSync(process.env.LOG, JSON.stringify(entry) + "\\n");
let kept = "nothing", n = 0;
await runLong(cmd, { completed: (text) => log({ completed: text }) }, {
  user: (text) => ({ role: "user", text }),
  step: async (system, history, running) => {
    log({ system, history, kept });
    const next = script[n++];
    if (next.lost) process.kill(process.pid, "SIGKILL");
    if (next.error) throw new Error(next.error);
    if (next.tool) {
      running(next.tool, { n });
      if (next.kill) process.kill(process.pid, "SIGKILL");
      kept = next.tool;
    }
    return { history: [...history, { role: "assistant", text: next.answer ?? next.tool }], answer: next.answer, cut: next.cut, inputTokens: next.read ?? 10 };
  },
  ask: async (prompt) => (log({ ask: prompt }), "SUMMARY"),
  extra: { get: () => kept, set: (v) => { kept = v; } },
}).catch((err) => { log({ failed: err.message }); process.exitCode = 1; });
`;

async function lab(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "longrun-"));
  t.after(() => fs.rmSync(dir, { recursive: true }));
  const sent = []; // the user's messages, and before which request each one is there
  let requests = 0;
  const server = http.createServer((req, res) => {
    requests++;
    const after = Number(new URL(req.url, "http://x").searchParams.get("after"));
    const messages = sent.filter((m) => m.at <= requests).slice(after).map((m, n) => ({ n, id: String(n), text: m.text }));
    res.end(JSON.stringify({ messages }));
  });
  await new Promise((ok) => server.listen(0, "127.0.0.1", ok));
  t.after(() => server.close());
  const run = async (cmd, script) => {
    const log = path.join(dir, "log");
    fs.rmSync(log, { force: true });
    requests = 0;
    const child = spawn(process.execPath, ["--input-type=module", "-e", worker], {
      cwd: path.dirname(fileURLToPath(import.meta.url)),
      stdio: ["pipe", "inherit", "inherit"], // the input stays open, as in a sandbox
      env: {
        ...process.env,
        LOG: log,
        YAAF_CONTEXT_TOKENS: "1000",
        TEST: JSON.stringify({
          script,
          cmd: {
            runId: "run_1", prompt: "build it", sessionToken: "t",
            messagesUrl: `http://127.0.0.1:${server.address().port}/`,
            nativeStatePath: path.join(dir, "native", "state.json"),
            agent: { runtime: { harness: "pi", model: "m", longRunning: true }, instructions: { system: "Be good." }, policies: {} },
            ...cmd,
          },
        }),
      },
    });
    await new Promise((ok) => child.on("exit", ok));
    return fs.readFileSync(log, "utf8").trim().split("\n").map((l) => JSON.parse(l));
  };
  return { run, sent };
}

const texts = (entry) => entry.history.map((m) => m.text);

test("a run gets the user's messages between its steps, and the thread's next run goes on", async (t) => {
  const { run, sent } = await lab(t);
  sent.push({ at: 2, text: "use blue" }, { at: 3, text: "and red" });
  const log = await run({}, [{ tool: "a" }, { answer: "blue it is" }, { answer: "and red" }]);
  assert.deepEqual(texts(log[0]), ["build it"]);
  assert.match(texts(log[1]).at(-1), /while you were working.*use blue/s);
  assert.equal(texts(log[2]).at(-1), "and red");
  assert.deepEqual(log.at(-1), { completed: "blue it is\n\nand red" });

  // The prompt, the answer and two messages: the history covers all of the thread.
  sent.length = 0;
  const messages = [{ role: "user", content: "build it" }];
  const next = await run({ runId: "run_2", prompt: "more", handoff: { total: 4, messages } }, [{ answer: "ok" }]);
  assert.equal(texts(next[0]).length, 7);
  assert.equal(next[0].kept, "a");
  assert.doesNotMatch(next[0].system, /Prior Conversation/);
  // Another harness answered since then, so a new one starts from what the thread says.
  const other = await run({ runId: "run_3", prompt: "again", handoff: { total: 9, messages } }, [{ answer: "ok" }]);
  assert.deepEqual(texts(other[0]), ["again"]);
  assert.match(other[0].system, /Prior Conversation/);
});

test("another sandbox goes on after the last step, and knows which call was cut short", async (t) => {
  const { run } = await lab(t);
  await run({}, [{ tool: "first" }, { tool: "second", kill: true }]);
  const log = await run({ restarted: true }, [{ answer: "done" }]);
  const [prompt, first, again] = texts(log[0]);
  assert.deepEqual([prompt, first, texts(log[0]).length], ["build it", "first", 3]);
  assert.match(again, /interrupted.*build it.*had begun.*second \{"n":2\}/s);
  assert.equal(log[0].kept, "first");
  // It was lost after it saved its answer: the answer is sent, and the model isn't asked.
  assert.deepEqual(await run({ restarted: true }, []), [{ completed: "done" }]);
});

test("a lost sandbox doesn't cost the start of an answer that was cut off", async (t) => {
  const { run } = await lab(t);
  await run({}, [{ answer: "one, ", cut: true }, { lost: true }]);
  const log = await run({ restarted: true }, [{ answer: "two" }]);
  assert.match(texts(log[0]).at(-1), /Go on exactly where it stopped/);
  assert.deepEqual(log.at(-1), { completed: "one, two" });
});

test("a lost sandbox doesn't cost an earlier answer of the run", async (t) => {
  const { run, sent } = await lab(t);
  sent.push({ at: 2, text: "and red" });
  await run({}, [{ answer: "FIRST" }, { lost: true }]);
  sent[0].at = 1; // the next sandbox gets it with the prompt
  const log = await run({ restarted: true }, [{ answer: "SECOND" }]);
  assert.deepEqual(log.at(-1), { completed: "FIRST\n\nSECOND" });
  sent.length = 0;
  assert.deepEqual((await run({ runId: "run_2" }, [{ answer: "ok" }])).at(-1), { completed: "ok" });
});

test("a long history becomes a summary, with the user's own words", async (t) => {
  const { run, sent } = await lab(t);
  sent.push({ at: 2, text: "use blue" });
  const log = await run({}, [{ tool: "a", read: 2000 }, { error: "prompt is too long: 9 tokens" }, { tool: "b" }, { answer: "ok" }]);
  assert.match(log[1].ask, /as JSON.*build it/s);
  assert.equal(log[2].history.length, 1);
  assert.match(texts(log[2])[0], /build it.*use blue.*SUMMARY/s);
  // One message can't get shorter.
  assert.match(log.at(-1).failed, /too long/);
  const second = await run({ runId: "run_2" }, [{ tool: "a" }, { error: "context length exceeded" }, { answer: "ok" }]);
  assert.ok(second.some((e) => e.ask));
  assert.deepEqual(second.at(-1), { completed: "ok" });
});

test("a run stops at its limit of turns", async (t) => {
  const { run } = await lab(t);
  const agent = { runtime: { longRunning: true }, instructions: {}, policies: { budgets: { maxTurnsPerRun: 2 } } };
  const log = await run({ agent }, [{ tool: "a" }, { tool: "b" }, { answer: "no" }]);
  assert.match(log.at(-1).failed, /stopped after 2 turns/);
});

test("errors about the length are told from others", () => {
  for (const s of [
    "This model's maximum context length is 128000 tokens.",
    "prompt is too long: 210000 tokens > 200000 maximum",
    "The input token count (1200000) exceeds the maximum number of tokens allowed (1048576).",
    "Your input exceeds the context window of this model.",
  ]) assert.ok(tooLong(new Error(s)), s);
  assert.ok(tooLong(new Error("429 Request too large for gpt-5 on tokens per min (TPM): Limit 30000, Requested 40000")));
  for (const s of ["429 You have exceeded token rate limit", "Rate limit exceeded: tokens per minute", "429 rate limit reached for tokens per min", "500 internal error", "the budget of the workspace is used up"]) assert.ok(!tooLong(new Error(s)), s);
});
