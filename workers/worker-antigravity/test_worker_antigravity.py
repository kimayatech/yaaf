#!/usr/bin/env python3
"""Runs the worker with Google's real Antigravity SDK against a simulated Gemini API and MCP server.

Needs the SDK: `make antigravity`, then run this file with workers/worker-antigravity/.venv/bin/python.
"""
from __future__ import annotations

import importlib.util
import json
import os
import subprocess
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import worker

TOKEN = "yaaf_sess_tok_123"


class Simulator(ThreadingHTTPServer):
    """Gemini's streaming API under /llm/gemini and a one-tool MCP server under /mcp."""

    daemon_threads = True

    def __init__(self, tool_error: bool = False, tool_output: str = "RESULT-42", always_call: bool = False, status: int = 200):
        super().__init__(("127.0.0.1", 0), Handler)
        self.tool_error, self.tool_output, self.always_call, self.status = tool_error, tool_output, always_call, status
        self.model_requests: list[dict] = []
        self.tool_calls: list[dict] = []
        threading.Thread(target=self.serve_forever, daemon=True).start()

    @property
    def url(self) -> str:
        return f"http://127.0.0.1:{self.server_address[1]}"


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server: Simulator

    def log_message(self, *args) -> None:
        pass

    def _reply(self, status: int, body: bytes = b"", kind: str = "application/json") -> None:
        self.send_response(status)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self) -> None:
        self._reply(405)

    do_DELETE = do_GET

    def _body(self) -> dict:
        if self.headers.get("Transfer-Encoding") != "chunked":
            return json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or b"{}")
        raw = b""
        while size := int(self.rfile.readline().strip() or b"0", 16):
            raw += self.rfile.read(size)
            self.rfile.readline()
        self.rfile.readline()
        return json.loads(raw)

    def do_POST(self) -> None:
        body = self._body()
        if self.path == "/mcp":
            self._mcp(body)
        else:
            self._gemini(body)

    def _mcp(self, msg: dict) -> None:
        if self.headers.get("Authorization") != f"Bearer {TOKEN}":
            return self._reply(401)
        if "id" not in msg:
            return self._reply(202)
        params = msg.get("params") or {}
        result: dict = {}
        if msg["method"] == "initialize":
            result = {
                "protocolVersion": "2025-03-26",
                "capabilities": {"tools": {}},
                "serverInfo": {"name": "yaaf", "version": "1"},
            }
        elif msg["method"] == "tools/list":
            schema = {"type": "object", "properties": {"q": {"type": "string"}}}
            result = {"tools": [{"name": "docs__search", "description": "Search the docs", "inputSchema": schema}]}
        elif msg["method"] == "tools/call":
            self.server.tool_calls.append(params)
            result = {"content": [{"type": "text", "text": self.server.tool_output}], "isError": self.server.tool_error}
        self._reply(200, json.dumps({"jsonrpc": "2.0", "id": msg["id"], "result": result}).encode())

    def _gemini(self, req: dict) -> None:
        self.server.model_requests.append({"path": self.path, "key": self.headers.get("x-goog-api-key"), "body": req})
        if self.server.status != 200:
            error = {"error": {"code": self.server.status, "message": "API key not valid", "status": "INVALID_ARGUMENT"}}
            return self._reply(self.server.status, json.dumps(error).encode())
        answered = "functionResponse" in json.dumps(req.get("contents"))
        search = next((n for n in tool_names(req) if n.endswith("docs__search")), None)
        if search and (self.server.always_call or not answered):
            part = {"functionCall": {"name": search, "args": {"q": "hi"}}}
        else:
            part = {"text": "All done."}
        chunk = {
            "candidates": [{"content": {"role": "model", "parts": [part]}, "finishReason": "STOP", "index": 0}],
            "usageMetadata": {"promptTokenCount": 11, "candidatesTokenCount": 7, "totalTokenCount": 18},
        }
        self._reply(200, f"data: {json.dumps(chunk)}\n\n".encode(), "text/event-stream")


def tool_names(req: dict) -> list[str]:
    return [f["name"] for t in req.get("tools") or [] for f in t.get("functionDeclarations") or []]


class TestWithSDK(unittest.TestCase):
    def run_worker(self, sim: Simulator, tools: dict | None = None, policies: dict | None = None, ok: bool = True) -> list[dict]:
        self.addCleanup(sim.server_close)
        self.addCleanup(sim.shutdown)
        with tempfile.TemporaryDirectory() as tmp:
            (Path(tmp) / "ws").mkdir()
            (Path(tmp) / "tmp").mkdir()
            start_run = {
                "runId": "run_1",
                "threadId": "thr_1",
                "prompt": "Search the docs",
                "mcpProxyUrl": f"{sim.url}/mcp",
                "sessionToken": TOKEN,
                "workspaceDir": str(Path(tmp) / "ws"),
                "nativeStatePath": str(Path(tmp) / "state.json"),
                "agent": {
                    "metadata": {"id": "agt_1"},
                    "instructions": {"system": "Be precise."},
                    "runtime": {"harness": "antigravity-sdk", "model": "gemini-4-neon"},
                    "tools": tools or {},
                    "policies": policies or {},
                },
            }
            proc = subprocess.run(
                [sys.executable, str(Path(worker.__file__).resolve())],
                input=json.dumps({"type": "start_run", "startRun": start_run}) + "\n",
                text=True,
                capture_output=True,
                timeout=60,
                env={
                    "PATH": os.environ["PATH"],
                    "HOME": tmp,
                    "TMPDIR": str(Path(tmp) / "tmp"),
                    "YAAF_AGY_MODE": "sdk",
                    "GEMINI_API_KEY": TOKEN,
                    "GOOGLE_GEMINI_BASE_URL": f"{sim.url}/llm/gemini",
                },
            )
            detail = f"stderr: {proc.stderr}\nstdout: {proc.stdout}"
            self.assertEqual(proc.returncode == 0, ok, detail)
            if ok:
                self.assertEqual(json.loads((Path(tmp) / "state.json").read_text())["engine"], "google-antigravity")
            self.assertEqual(list((Path(tmp) / "tmp").glob("yaaf_agy_*")), [], "the SDK's session files must not outlive the run")
        return [json.loads(line) for line in proc.stdout.splitlines() if line.strip()]

    def payloads(self, events: list[dict], kind: str) -> list[dict]:
        return [e["payload"] for e in events if e["type"] == kind]

    def test_calls_yaaf_tools_and_reports_them(self):
        sim = Simulator()
        events = self.run_worker(sim)
        first = sim.model_requests[0]
        self.assertEqual(first["path"], "/llm/gemini/v1beta/models/gemini-4-neon:streamGenerateContent?alt=sse")
        self.assertEqual(first["key"], TOKEN)
        self.assertIn("Be precise.", json.dumps(first["body"].get("systemInstruction")))
        self.assertEqual((sim.tool_calls[0]["name"], sim.tool_calls[0]["arguments"]), ("docs__search", {"q": "hi"}))
        started, result = self.payloads(events, "tool.call.started")[0], self.payloads(events, "tool.call.result")[0]
        self.assertEqual((started["toolName"], started["args"]), ("docs__search", {"q": "hi"}))
        self.assertEqual((result["callId"], result["output"], result["isError"]), (started["callId"], "RESULT-42", False))
        self.assertEqual(self.payloads(events, "run.completed")[0]["finalText"], "All done.")
        usage = self.payloads(events, "usage.metrics")[0]
        self.assertEqual((usage["inputTokens"], usage["outputTokens"]), (22, 14))

    def test_native_tools_stay_off(self):
        # They would bypass yaaf's proxy, and with it tool rules, approvals and confinement.
        workspace = {"builtIn": {"workspace": {"enabled": True}}}
        with_bash = {"builtIn": {"workspace": {"enabled": True, "bash": True}}}
        rules = {"toolRules": [{"pattern": "docs__*", "action": "warn"}]}
        allowed = {"mcp_yaaf_docs__search", "list_resources", "read_resource"}
        for name, tools, policies, extra in [
            ("default", None, None, set()),
            ("workspace", workspace, None, set()),
            ("bash", with_bash, None, {"run_command"}),
            ("bash with rules", with_bash, rules, set()),
            ("bash with an allowlist", with_bash, {"allowedTools": ["docs__search"]}, set()),
        ]:
            with self.subTest(name):
                sim = Simulator()
                self.run_worker(sim, tools, policies)
                self.assertIn("mcp_yaaf_docs__search", tool_names(sim.model_requests[0]["body"]))
                unexpected = set(tool_names(sim.model_requests[0]["body"])) - allowed
                self.assertEqual(unexpected & {"run_command"}, extra)
                self.assertLessEqual(unexpected, extra | ({"manage_task"} if extra else set()))

    def test_tool_errors_are_reported(self):
        events = self.run_worker(Simulator(tool_error=True, tool_output="Tool execution blocked by policy"))
        result = self.payloads(events, "tool.call.result")[0]
        self.assertTrue(result["isError"])
        self.assertIn("blocked by policy", result["output"])

    def test_long_tool_output_reaches_the_model(self):
        # By default the SDK writes MCP output over 4 KB to a file, which an agent without file tools
        # can't read. Past about 50 KB it always cuts the output and tells the model so.
        sim = Simulator(tool_output="x" * 40_000 + "THE-END")
        self.run_worker(sim)
        sent = json.dumps(sim.model_requests[-1]["body"]["contents"])
        self.assertTrue("THE-END" in sent, f"the model got {len(sent)} characters ending in {sent[-200:]}")

    def test_turn_limit_and_model_errors_fail_the_run(self):
        events = self.run_worker(Simulator(always_call=True), policies={"budgets": {"maxTurnsPerRun": 3}}, ok=False)
        self.assertIn("stopped after 3 model calls", self.payloads(events, "run.failed")[0]["error"])
        self.assertGreater(self.payloads(events, "usage.metrics")[0]["inputTokens"], 0)
        events = self.run_worker(Simulator(status=400), ok=False)
        self.assertIn("API key not valid", self.payloads(events, "run.failed")[0]["error"])


class TestModelConfig(unittest.TestCase):
    def config(self, overrides: dict, project: str = "", vertex_key: str = "", base_url: str = "", api_key: str = TOKEN) -> dict:
        from google.antigravity import GeminiAPIEndpoint, LocalAgentConfig, ModelTarget, VertexEndpoint

        cfg = worker._model_config(
            {"sessionToken": TOKEN}, "gemini-4-carbon", base_url, api_key, overrides,
            bool(overrides.get("vertex")), project, "europe-west4", vertex_key,
            ModelTarget, GeminiAPIEndpoint, VertexEndpoint,
        )
        LocalAgentConfig(**cfg)  # the SDK accepts it
        cfg["model"].endpoint.validate_endpoint()
        return cfg

    def test_vertex_with_application_default_credentials(self):
        endpoint = self.config({"vertex": True}, project="acme-prod-gcp")["model"].endpoint
        self.assertEqual((endpoint.project, endpoint.location, endpoint.api_key), ("acme-prod-gcp", "europe-west4", None))

    def test_vertex_express_uses_its_own_key(self):
        self.assertEqual(self.config({"vertex": True}, vertex_key="vk")["model"].endpoint.api_key, "vk")

    def test_the_session_token_only_goes_to_the_proxy(self):
        for overrides, key, base in [
            ({"vertex": True}, "", ""),
            ({"vertex": True}, TOKEN, ""),
            ({}, "", "https://generativelanguage.googleapis.com"),
        ]:
            with self.assertRaisesRegex(RuntimeError, "(?i)refusing to"):
                self.config(overrides, vertex_key=key, base_url=base)
        self.config({}, base_url="http://127.0.0.1:8091/llm/gemini")


class TestCompatStreamChatCompletion(unittest.TestCase):
    """Covers OpenAI-compat SSE parsing shared by worker-antigravity and worker-python."""

    def _worker_modules(self):
        py_worker_path = Path(worker.__file__).resolve().parent.parent / "worker-python" / "worker.py"
        spec = importlib.util.spec_from_file_location("yaaf_worker_python_under_test", py_worker_path)
        py_mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(py_mod)
        return [("worker-antigravity", worker), ("worker-python", py_mod)]

    def test_parallel_tool_calls_without_index_and_extra_content(self):
        chunks = [
            {
                "choices": [{
                    "delta": {
                        "role": "assistant",
                        "tool_calls": [{
                            "id": "call_a",
                            "type": "function",
                            "extra_content": {"google": {"thought_signature": "sig-abc"}},
                            "function": {"name": "memory_store", "arguments": '{"key":"k","value":"v"}'},
                        }],
                    },
                }],
            },
            {
                "choices": [{
                    "delta": {
                        "role": "assistant",
                        "tool_calls": [{
                            "id": "call_b",
                            "type": "function",
                            "function": {"name": "workspace_write_file", "arguments": '{"path":"p.txt","content":"hi"}'},
                        }],
                    },
                }],
            },
            {
                "choices": [{"delta": {"role": "assistant"}, "finish_reason": "stop"}],
                "usage": {"prompt_tokens": 12, "completion_tokens": 34},
            },
        ]

        class SSEHandler(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def do_POST(self):
                length = int(self.headers.get("Content-Length") or 0)
                self.rfile.read(length)
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.end_headers()
                for c in chunks:
                    self.wfile.write(f"data: {json.dumps(c)}\n\n".encode())
                self.wfile.write(b"data: [DONE]\n\n")

        srv = ThreadingHTTPServer(("127.0.0.1", 0), SSEHandler)
        t = threading.Thread(target=srv.serve_forever, daemon=True)
        t.start()
        try:
            url = f"http://127.0.0.1:{srv.server_address[1]}"
            for mod_name, mod in self._worker_modules():
                emitter = mod.WorkerEmitter({"runId": "r1", "threadId": "t1", "agent": {"runtime": {}}})
                text, tool_calls, tin, tout = mod.stream_chat_completion(
                    url, "test-key", "gemini-3.8-flash", [{"role": "user", "content": "hi"}], [], emitter,
                )
                self.assertEqual(text, "")
                self.assertEqual((tin, tout), (12, 34))
                self.assertEqual(len(tool_calls), 2, f"{mod_name} collapsed parallel tool calls: {tool_calls}")
                self.assertEqual(tool_calls[0]["id"], "call_a")
                self.assertEqual(tool_calls[0]["function"]["name"], "memory_store")
                self.assertEqual(tool_calls[0].get("extra_content"), {"google": {"thought_signature": "sig-abc"}})
                self.assertEqual(tool_calls[1]["id"], "call_b")
                self.assertEqual(tool_calls[1]["function"]["name"], "workspace_write_file")
        finally:
            srv.shutdown()
            srv.server_close()

    def test_http_error_includes_response_body(self):
        class ErrHandler(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def do_POST(self):
                length = int(self.headers.get("Content-Length") or 0)
                self.rfile.read(length)
                body = b'{"error":{"message":"missing thought_signature"}}'
                self.send_response(400)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        srv = ThreadingHTTPServer(("127.0.0.1", 0), ErrHandler)
        t = threading.Thread(target=srv.serve_forever, daemon=True)
        t.start()
        try:
            url = f"http://127.0.0.1:{srv.server_address[1]}"
            for _mod_name, mod in self._worker_modules():
                emitter = mod.WorkerEmitter({"runId": "r1", "threadId": "t1", "agent": {"runtime": {}}})
                with self.assertRaisesRegex(RuntimeError, "missing thought_signature"):
                    mod.stream_chat_completion(url, "test-key", "gemini-3.8-flash", [], [], emitter)
        finally:
            srv.shutdown()
            srv.server_close()


if __name__ == "__main__":
    unittest.main()
