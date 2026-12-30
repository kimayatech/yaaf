import hashlib
import hmac
import json
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from yaaf_ai import YaafClient, YaafError, verify_webhook_signature


class FakeYaaf(BaseHTTPRequestHandler):
    calls = []

    def log_message(self, *args):
        pass

    def _json(self, code, body):
        raw = json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_POST(self):
        n = int(self.headers.get("Content-Length") or 0)
        body = json.loads(self.rfile.read(n) or b"{}")
        FakeYaaf.calls.append((self.path, body, self.headers))
        if self.path == "/v1/agents/agt_1/runs":
            self._json(202, {"id": "run_1", "status": "running"})
        elif self.path in ("/v1/threads/thr_1/messages", "/v1/threads/thr_empty/messages"):
            self._json(202, {"runId": "run_2", "threadId": "thr_1"})
        elif self.path == "/v1/runs/run_1/cancel":
            self._json(200, {"id": "run_1", "status": "cancelled", "finalText": "So far"})
        elif self.path == "/v1/runs/run_1/messages":
            self._json(202, {"runId": "run_1", "messageId": body["messageId"]})
        elif self.path in ("/v1/auth/end-user-token", "/v1/threads"):
            self._json(200, {"token": "t", "id": "thr_9"})
        else:
            self._json(404, {"error": "agent not found"})

    def do_PUT(self):
        self.do_other()

    def do_DELETE(self):
        self.do_other()

    def do_other(self):
        n = int(self.headers.get("Content-Length") or 0)
        FakeYaaf.calls.append((self.command + " " + self.path, json.loads(self.rfile.read(n) or b"null"), self.headers))
        self._json(200, {"deleted": True})

    def do_GET(self):
        if self.path.startswith("/v1/threads/thr_empty/events"):
            self._json(200, {"events": None})
        elif self.path in ("/v1/agents", "/v1/webhooks") or self.path.startswith("/v1/runs?"):
            self._json(200, {"agents": None, "webhooks": None, "runs": None})
        elif self.path == "/v1/runs/run_null/events":
            self._json(200, {"events": None})
        elif self.path.startswith("/v1/threads/thr_denied/stream"):
            self._json(403, {"error": "agent not allowed for this token"})
        elif self.path.startswith("/v1/threads/thr_silent/stream"):
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            self.wfile.write(b": ping\n\n")
            self.wfile.flush()
            time.sleep(2)
        elif self.path.startswith("/v1/threads/thr_empty/stream"):
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            ev = {"seq": 1, "runId": "run_2", "type": "run.completed", "payload": {}}
            self.wfile.write(f"data: {json.dumps(ev)}\n\n".encode())
            self.wfile.flush()
        elif self.path.startswith("/v1/runs/run_"):
            self._json(200, {"id": self.path.rsplit("/", 1)[1], "status": "completed", "finalText": "done"})
        elif self.path.startswith("/v1/threads/thr_1/events"):
            self._json(200, {"events": [{"seq": 3}]})
        elif self.path.startswith("/v1/threads/thr_1/stream"):
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            for seq, typ in [(4, "message.delta"), (5, "run.completed"), (6, "never.sent")]:
                ev = {"seq": seq, "runId": "run_2", "type": typ, "payload": {}}
                self.wfile.write(f"id: {seq}\ndata: {json.dumps(ev)}\n\n".encode())
                self.wfile.flush()
        else:
            self._json(404, {"error": "not found"})


class ClientTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.srv = ThreadingHTTPServer(("127.0.0.1", 0), FakeYaaf)
        threading.Thread(target=cls.srv.serve_forever, daemon=True).start()
        cls.client = YaafClient(f"http://127.0.0.1:{cls.srv.server_port}", api_key="k1")

    @classmethod
    def tearDownClass(cls):
        cls.srv.shutdown()

    def test_create_and_wait(self):
        run = self.client.create_run("agt_1", "hi", environment="prod")
        self.assertEqual(run["id"], "run_1")
        path, body, headers = FakeYaaf.calls[-1]
        self.assertEqual(body, {"prompt": "hi", "environment": "prod"})
        self.assertEqual(headers.get("X-Yaaf-API-Key"), "k1")
        self.assertEqual(self.client.wait_for_run("run_1")["finalText"], "done")

    def test_cancel_run(self):
        run = self.client.cancel_run("run_1")
        self.assertEqual((run["status"], run["finalText"]), ("cancelled", "So far"))
        self.assertEqual(FakeYaaf.calls[-1][0], "/v1/runs/run_1/cancel")

    def test_send_run_message(self):
        self.client.send_run_message("run_1", "Also check the tests", message_id="m1")
        path, body, _ = FakeYaaf.calls[-1]
        self.assertEqual((path, body), ("/v1/runs/run_1/messages", {"content": "Also check the tests", "messageId": "m1"}))

    def test_error(self):
        with self.assertRaises(YaafError) as ctx:
            self.client.create_agent({})
        self.assertEqual(ctx.exception.status, 404)
        self.assertEqual(ctx.exception.message, "agent not found")

    def test_chat_streams_until_run_ends(self):
        self.assertEqual(self.client.chat("thr_1", "hello"), "done")
        events = list(self.client.stream("thr_1", until_run="run_2"))
        self.assertEqual([e["type"] for e in events], ["message.delta", "run.completed"])

    def test_null_lists_read_as_empty(self):
        self.assertEqual(self.client.thread_events("thr_empty"), [])
        self.assertEqual(self.client.run_events("run_null"), [])
        self.assertEqual(self.client.list_agents(), [])
        self.assertEqual(self.client.list_runs(), [])
        self.assertEqual(self.client.list_webhooks(), [])

    def test_chat_on_thread_with_null_events(self):
        self.assertEqual(self.client.chat("thr_empty", "hello"), "done")

    def test_stream_error_parses_json(self):
        with self.assertRaises(YaafError) as ctx:
            list(self.client.stream("thr_denied"))
        self.assertEqual(ctx.exception.status, 403)
        self.assertEqual(ctx.exception.message, "agent not allowed for this token")
        self.assertEqual(ctx.exception.body, {"error": "agent not allowed for this token"})

    def test_stream_read_timeout(self):
        c = YaafClient(self.client.base_url, api_key="k1", stream_read_timeout=0.3)
        start = time.monotonic()
        with self.assertRaises(TimeoutError):
            list(c.stream("thr_silent"))
        self.assertLess(time.monotonic() - start, 1.5)

    def test_stream_falls_back_when_socket_unreachable(self):
        import urllib.request

        import yaaf_ai.client as yc

        opened = []
        real_urlopen = urllib.request.urlopen

        def recording_urlopen(req, timeout=None):
            opened.append(timeout)
            return real_urlopen(req, timeout=timeout)

        saved = (yc._set_read_timeout, urllib.request.urlopen, yc._socket_timeout_supported)
        yc._set_read_timeout = lambda resp, seconds: False
        urllib.request.urlopen = recording_urlopen
        yc._socket_timeout_supported = None
        try:
            c = YaafClient(self.client.base_url, api_key="k1", stream_connect_timeout=2.0, stream_read_timeout=5.0)
            events = list(c.stream("thr_1", until_run="run_2"))
            self.assertEqual([e["type"] for e in events], ["message.delta", "run.completed"])
            # Opened with the connect timeout, found the socket unreachable,
            # reopened with one timeout that outlasts the 15s heartbeat.
            self.assertEqual(opened, [2.0, 30.0])
            opened.clear()
            list(c.stream("thr_1", until_run="run_2"))
            self.assertEqual(opened, [30.0])  # remembered: no second open
            c = YaafClient(self.client.base_url, api_key="k1", stream_read_timeout=120.0)
            opened.clear()
            list(c.stream("thr_1", until_run="run_2"))
            self.assertEqual(opened, [120.0])
        finally:
            yc._set_read_timeout, urllib.request.urlopen, yc._socket_timeout_supported = saved

    def test_set_read_timeout_reports_support(self):
        import yaaf_ai.client as yc

        self.assertFalse(yc._set_read_timeout(object(), 1.0))
        self.assertIsNone(yc._fallback_stream_timeout(None))
        self.assertEqual(yc._fallback_stream_timeout(0.5), 30.0)

    def test_stream_timeout_defaults(self):
        c = YaafClient("http://x")
        self.assertEqual(c.stream_connect_timeout, 10.0)
        self.assertEqual(c.stream_read_timeout, 300.0)

    def test_end_user_token_header(self):
        c = YaafClient(self.client.base_url, token="a.b.c")
        self.assertEqual(c._headers()["Authorization"], "Bearer a.b.c")

    def test_customer_accounts(self):
        c = self.client
        FakeYaaf.calls.clear()
        c.mint_end_user_token("ann", agent_ids=["agt_1"], account_id="globex")
        c.create_thread("agt_1", "ann", account_id="globex")
        c.create_run("agt_1", "hi", end_user_id="ann", account_id="globex")
        c.mint_end_user_token("ann", agent_ids=["agt_1"])
        self.assertEqual([b.get("accountId") for _, b, _ in FakeYaaf.calls], ["globex"] * 3 + [None])
        FakeYaaf.calls.clear()
        c.update_account("globex", name="Globex", limits={"runsPerDay": 5})
        c.delete_end_user("a/b", account_id="globex")
        c.delete_end_user("ann")
        c.delete_account("globex")
        self.assertEqual([(p, b) for p, b, _ in FakeYaaf.calls], [
            ("PUT /v1/accounts/globex", {"name": "Globex", "limits": {"runsPerDay": 5}}),
            ("DELETE /v1/users/a%2Fb?accountId=globex", None),
            ("DELETE /v1/users/ann", None),
            ("DELETE /v1/accounts/globex", None),
        ])
        # An empty id would name another user, the one without an account.
        for call in (lambda: c.delete_end_user("ann", account_id=""), lambda: c.mint_end_user_token("ann", account_id=""),
                     lambda: c.create_thread("agt_1", "ann", account_id="")):
            self.assertRaises(ValueError, call)


class SignatureTest(unittest.TestCase):
    def test_verify(self):
        body, secret, ts = b'{"type":"run.completed"}', "whsec_x", 1_800_000_000
        v1 = hmac.new(secret.encode(), f"{ts}.".encode() + body, hashlib.sha256).hexdigest()
        header = f"t={ts},v1={v1}"
        self.assertTrue(verify_webhook_signature(body, header, secret, now=ts + 10))
        self.assertFalse(verify_webhook_signature(body + b" ", header, secret, now=ts))
        self.assertFalse(verify_webhook_signature(body, header, "other", now=ts))
        self.assertFalse(verify_webhook_signature(body, header, secret, now=ts + 3600))
        self.assertFalse(verify_webhook_signature(body, "garbage", secret, now=ts))
        self.assertFalse(verify_webhook_signature(body, f"t={ts},v1=\u00e9\u00e9", secret, now=ts))

    def test_verify_edge_cases(self):
        body, secret, ts = b'{"type":"run.completed"}', "whsec_x", 1_800_000_000
        v1 = hmac.new(secret.encode(), f"{ts}.".encode() + body, hashlib.sha256).hexdigest()
        # A missing header is a failed check, not a crash.
        self.assertFalse(verify_webhook_signature(body, None, secret, now=ts))
        self.assertFalse(verify_webhook_signature(body, "", secret, now=ts))
        # Whitespace after the comma is accepted.
        self.assertTrue(verify_webhook_signature(body, f"t={ts}, v1={v1}", secret, now=ts))
        self.assertTrue(verify_webhook_signature(body, f" t={ts} , v1={v1} ", secret, now=ts))
        # An empty secret never verifies, even with a matching HMAC.
        forged = hmac.new(b"", f"{ts}.".encode() + body, hashlib.sha256).hexdigest()
        self.assertFalse(verify_webhook_signature(body, f"t={ts},v1={forged}", "", now=ts))
        self.assertFalse(verify_webhook_signature(body, f"t={ts},v1={v1}", None, now=ts))


if __name__ == "__main__":
    unittest.main()
