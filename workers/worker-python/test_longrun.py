"""Tests of longrun.py. The end-to-end tests cover lost sandboxes and real messages."""
import json
import os
import tempfile
import unittest
from unittest import mock

import longrun
from worker import build_system_prompt, save_native_state


class Emitter:
    final = None

    def completed(self, text):
        self.final = text


class FakeMessages:
    """What the user sends, by the request that gets it."""

    def __init__(self, sent):
        self.sent, self.received, self.requests = sent, 0, 0

    def meanwhile(self):
        self.requests += 1
        new = [{"text": self.sent[self.requests]}] if self.requests in self.sent else []
        self.received += len(new)
        return new

    finish = meanwhile


class LongRunTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.path = os.path.join(tmp.name, "native", "state.json")
        self.asked = []

    def run_long(self, script, sent=None, **cmd):
        seen, script, emitter = [], list(script), Emitter()

        def step(system, history, running):
            seen.append((system, [m["content"] for m in history]))
            kind, value, tokens = script.pop(0)
            if kind == "gone":
                raise KeyboardInterrupt
            if kind == "error":
                raise RuntimeError(value)
            if kind in ("tool", "lost"):
                running(value, {"n": 1})
            if kind == "lost":
                raise KeyboardInterrupt
            return history + [{"role": "assistant", "content": value}], value if kind in ("answer", "cut") else None, tokens, kind == "cut"

        def ask(prompt):
            self.asked.append(prompt)
            return "SUMMARY"

        cmd = {"runId": "run_1", "prompt": "build it", "nativeStatePath": self.path, "agent": {}, **cmd}
        with mock.patch.object(longrun, "RunMessages", lambda _: FakeMessages(sent or {})), mock.patch.object(longrun, "ROOM", 1000):
            longrun.run_long(cmd, emitter, step, ask, build_system_prompt, save_native_state)
        return seen, emitter.final

    def test_messages_and_the_next_run(self):
        seen, final = self.run_long([("tool", "a", 1), ("answer", "blue", 1), ("answer", "red", 1)], {2: "use blue", 3: "and red"})
        self.assertEqual(final, "blue\n\nred")
        self.assertIn("use blue", seen[1][1][-1])
        self.assertEqual(seen[2][1][-1], "and red")
        messages = [{"role": "user", "content": "build it"}]
        seen, _ = self.run_long([("answer", "ok", 1)], runId="run_2", prompt="more", handoff={"total": 4, "messages": messages})
        self.assertEqual(len(seen[0][1]), 7)
        self.assertNotIn("Prior Conversation", seen[0][0])
        # Another harness answered since then.
        seen, _ = self.run_long([("answer", "ok", 1)], runId="run_3", prompt="again", handoff={"total": 9, "messages": messages})
        self.assertEqual(seen[0][1], ["again"])
        self.assertIn("Prior Conversation", seen[0][0])

    def test_another_sandbox_goes_on(self):
        with self.assertRaises(KeyboardInterrupt):
            self.run_long([("tool", "first", 1), ("lost", "second", 1)])
        seen, final = self.run_long([("answer", "done", 1)], restarted=True)
        self.assertEqual(seen[0][1][:2], ["build it", "first"])
        self.assertRegex(seen[0][1][2], r'(?s)interrupted.*build it.*had begun.*second \{"n": 1\}')
        # The answer was saved but maybe not sent.
        self.assertEqual(self.run_long([], restarted=True), ([], "done"))

    def test_the_start_of_a_long_answer_is_kept(self):
        with self.assertRaises(KeyboardInterrupt):
            self.run_long([("cut", "one, ", 1), ("gone", "", 1)])
        seen, final = self.run_long([("answer", "two", 1)], restarted=True)
        self.assertIn("Go on exactly where it stopped", seen[0][1][-1])
        self.assertEqual(final, "one, two")

    def test_an_earlier_answer_is_kept(self):
        with self.assertRaises(KeyboardInterrupt):
            self.run_long([("answer", "FIRST", 1), ("gone", "", 1)], {2: "and red"})
        _, final = self.run_long([("answer", "SECOND", 1)], restarted=True)
        self.assertEqual(final, "FIRST\n\nSECOND")
        _, final = self.run_long([("answer", "ok", 1)], runId="run_2")
        self.assertEqual(final, "ok")

    def test_too_long(self):
        for text in ("HTTP 429: You have exceeded token rate limit", "Rate limit exceeded: tokens per minute"):
            self.assertFalse(longrun.too_long(RuntimeError(text)))
        for text in ("HTTP 429: Request too large on tokens per min", "HTTP 400: exceeds the maximum number of tokens"):
            self.assertTrue(longrun.too_long(RuntimeError(text)))

    def test_summary(self):
        seen, final = self.run_long([("tool", "a", 2000), ("tool", "b", 1), ("error", "HTTP 400: prompt is too long", 0), ("answer", "ok", 1)], {2: "use blue"})
        self.assertEqual((final, len(self.asked)), ("ok", 2))
        for want in ("build it", "use blue", "SUMMARY"):
            self.assertIn(want, seen[1][1][0])
        self.assertEqual(len(seen[3][1]), 1)
        with self.assertRaisesRegex(RuntimeError, "429"):
            self.run_long([("error", "HTTP 429 rate limit reached for tokens per min", 0)], runId="run_2")

    def test_limit_of_turns(self):
        with self.assertRaisesRegex(RuntimeError, "stopped after 2 turns"):
            self.run_long([("tool", "a", 1)] * 3, agent={"policies": {"budgets": {"maxTurnsPerRun": 2}}})


if __name__ == "__main__":
    unittest.main()
