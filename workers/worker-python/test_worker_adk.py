#!/usr/bin/env python3
"""Tests native Google ADK (LlmAgent + Runner + MCP tool bridge) execution in worker.py."""
from __future__ import annotations

import asyncio
import http.server
import inspect
import io
import json
import os
import subprocess
import sys
import tempfile
import threading
import unittest
from pathlib import Path


FAKE_ADK_CODE = '''
import types, sys

# Minimal faithful stub of google.adk and google.genai.types to exercise the
# exact LlmAgent + Runner + InMemorySessionService + MCP tool-calling contract.
class _Part:
    def __init__(self, text=""):
        self.text = text

class _Content:
    def __init__(self, role="user", parts=None):
        self.role = role
        self.parts = parts or []

class _Usage:
    def __init__(self, inp, out):
        self.prompt_token_count = inp
        self.candidates_token_count = out

class _Event:
    def __init__(self, text, partial=False, usage=None):
        self.content = _Content(role="model", parts=[_Part(text)])
        self.partial = partial
        self.usage_metadata = usage
    def is_final_response(self):
        return not self.partial

class LlmAgent:
    def __init__(self, name, model, instruction="", tools=None):
        self.name = name
        self.model = model
        self.instruction = instruction
        self.tools = tools or []

class InMemorySessionService:
    def __init__(self):
        self.sessions = {}
    async def create_session(self, app_name, user_id, session_id):
        self.sessions[(app_name, user_id, session_id)] = True
        return {"id": session_id}

class Runner:
    def __init__(self, agent, app_name, session_service):
        self.agent = agent
        self.app_name = app_name
        self.session_service = session_service
    async def run_async(self, user_id, session_id, new_message):
        # Invoke the wrapped MCP tool to prove schema/signature & MCP proxy wiring.
        tool_out = ""
        for fn in self.agent.tools:
            if fn.__name__ == "memory_search":
                tool_out = fn(query="deploy")
        yield _Event("ADK partial: ", partial=True)
        yield _Event(f"ADK final via {self.agent.model}: {tool_out}", partial=False, usage=_Usage(42, 18))
'''


class _MCPHandler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0"))
        body = json.loads(self.rfile.read(length).decode("utf-8"))
        method = body.get("method")
        if method == "initialize":
            res = {"protocolVersion": "2025-03-26", "capabilities": {}}
        elif method == "tools/list":
            res = {
                "tools": [
                    {
                        "name": "memory_search",
                        "description": "Search workspace memory",
                        "inputSchema": {
                            "type": "object",
                            "properties": {"query": {"type": "string"}},
                            "required": ["query"],
                        },
                    }
                ]
            }
        elif method == "tools/call":
            q = (body.get("params", {}).get("arguments") or {}).get("query", "")
            res = {"content": [{"type": "text", "text": f"found-memory:{q}"}], "isError": False}
        else:
            res = {}
        payload = json.dumps({"jsonrpc": "2.0", "id": body.get("id", 1), "result": res}).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def log_message(self, *args):
        pass


class TestGoogleADKWorker(unittest.TestCase):
    def test_native_adk_execution_and_mcp_tool_bridge(self):
        srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _MCPHandler)
        port = srv.server_address[1]
        t = threading.Thread(target=srv.serve_forever, daemon=True)
        t.start()
        try:
            with tempfile.TemporaryDirectory() as tmp:
                # Create fake google.adk + google.genai package tree on PYTHONPATH.
                pkg = Path(tmp) / "google"
                (pkg / "adk" / "agents").mkdir(parents=True)
                (pkg / "adk" / "runners").mkdir(parents=True)
                (pkg / "adk" / "sessions").mkdir(parents=True)
                (pkg / "genai").mkdir(parents=True)
                # Use PEP 420 namespace layout (no google/__init__.py) so it merges cleanly
                # with any system-installed google.* packages.
                (pkg / "adk" / "__init__.py").write_text("")
                (pkg / "adk" / "_impl.py").write_text(FAKE_ADK_CODE)
                (pkg / "adk" / "agents" / "__init__.py").write_text("from google.adk._impl import LlmAgent\n")
                (pkg / "adk" / "runners" / "__init__.py").write_text("from google.adk._impl import Runner\n")
                (pkg / "adk" / "sessions" / "__init__.py").write_text("from google.adk._impl import InMemorySessionService\n")
                (pkg / "genai" / "__init__.py").write_text("from google.adk._impl import _Content as Content, _Part as Part\n")
                (pkg / "genai" / "types.py").write_text("from google.adk._impl import _Content as Content, _Part as Part\n")

                state_file = str(Path(tmp) / "adk_state.json")
                start_cmd = {
                    "type": "start_run",
                    "startRun": {
                        "runId": "run_adk_1",
                        "threadId": "thr_adk_1",
                        "endUserId": "usr_adk_1",
                        "prompt": "Find deploy info",
                        "mcpProxyUrl": f"http://127.0.0.1:{port}/mcp",
                        "sessionToken": "tok_test",
                        "nativeStatePath": state_file,
                        "agent": {
                            "metadata": {"id": "agt_adk", "name": "adk-assistant"},
                            "instructions": {"system": "Be helpful."},
                            "runtime": {"harness": "google-adk", "model": "gemini-2.5-flash"},
                        },
                    },
                }

                env = os.environ.copy()
                env["PYTHONPATH"] = tmp + (os.pathsep + env["PYTHONPATH"] if env.get("PYTHONPATH") else "")
                env["YAAF_ADK_MODE"] = "adk"
                env.pop("GOOGLE_ADK_BASE_URL", None)
                worker_path = str(Path(__file__).resolve().parent / "worker.py")
                proc = subprocess.run(
                    [sys.executable, worker_path],
                    input=json.dumps(start_cmd) + "\n",
                    text=True,
                    capture_output=True,
                    env=env,
                    timeout=20,
                )
                self.assertEqual(proc.returncode, 0, f"stderr: {proc.stderr}\nstdout: {proc.stdout}")
                events = [json.loads(line) for line in proc.stdout.splitlines() if line.strip()]
                types = [e["type"] for e in events]
                self.assertIn("tool.call.started", types)
                self.assertIn("tool.call.result", types)
                self.assertIn("usage.metrics", types)
                self.assertIn("run.completed", types)

                completed = [e for e in events if e["type"] == "run.completed"][0]
                self.assertIn("found-memory:deploy", completed["payload"]["finalText"])

                usage = [e for e in events if e["type"] == "usage.metrics"][0]
                self.assertEqual(usage["payload"]["inputTokens"], 42)
                self.assertEqual(usage["payload"]["outputTokens"], 18)

                saved = json.loads(Path(state_file).read_text())
                self.assertEqual(saved["engine"], "google-adk")
        finally:
            srv.shutdown()
            srv.server_close()


def _load_worker():
    import importlib.util as ilu

    spec = ilu.spec_from_file_location("yaaf_worker_py", str(Path(__file__).resolve().parent / "worker.py"))
    mod = ilu.module_from_spec(spec)
    assert spec.loader is not None
    spec.loader.exec_module(mod)
    return mod


class _RecordingMCP:
    def __init__(self):
        self.calls = []

    def call_tool(self, name, args):
        self.calls.append((name, args))
        return "ok", False


class _NullEmitter:
    def tool_started(self, *a):
        pass

    def tool_result(self, *a):
        pass


class TestADKToolBridge(unittest.TestCase):
    def test_non_identifier_parameters_are_mapped(self):
        worker = _load_worker()
        mcp = _RecordingMCP()
        fn = worker.make_adk_mcp_tool(
            {
                "name": "search",
                "inputSchema": {
                    "type": "object",
                    "properties": {"from": {"type": "string"}, "max-results": {"type": "integer"}, "q": {"type": "string"}},
                    "required": ["q"],
                },
            },
            mcp,
            _NullEmitter(),
        )
        names = list(inspect.signature(fn).parameters)
        self.assertEqual(names[0], "q")
        self.assertIn("from_", names)
        self.assertIn("max_results", names)
        fn(q="x", from_="2026-01-01", max_results=5)
        self.assertEqual(mcp.calls[-1], ("search", {"q": "x", "from": "2026-01-01", "max-results": 5}))

    def test_adk_mode_refuses_to_bypass_the_proxy(self):
        worker = _load_worker()
        worker._has_google_adk = lambda: True
        old = os.environ.get("YAAF_ADK_MODE")
        os.environ["YAAF_ADK_MODE"] = "adk"
        try:
            self.assertFalse(worker.should_use_google_adk("http://10.0.0.5:8091/google"))
            self.assertTrue(worker.should_use_google_adk("https://generativelanguage.googleapis.com/v1beta"))
            self.assertTrue(worker.should_use_google_adk("https://us-central1-aiplatform.googleapis.com/v1"))
            self.assertFalse(worker.should_use_google_adk("https://proxy.example/generativelanguage.googleapis.com"))
            self.assertFalse(worker.should_use_google_adk("https://generativelanguage.googleapis.com.example/v1beta"))
        finally:
            if old is None:
                os.environ.pop("YAAF_ADK_MODE", None)
            else:
                os.environ["YAAF_ADK_MODE"] = old

    def test_errors_in_a_stream(self):
        worker = _load_worker()
        old = worker.urllib.request.urlopen
        try:
            for error, final in (
                ({"code": "insufficient_quota", "message": "You exceeded your quota"}, True),
                ({"code": 400, "status": "INVALID_ARGUMENT"}, True),
                ({"type": "invalid_request_error", "code": None}, True),
                ({"code": "invalid_api_key"}, True),
                ({"code": 429, "message": "Quota exceeded for input tokens"}, False),
                ({"code": 503, "status": "UNAVAILABLE"}, False),
                ({"type": "server_error", "code": None}, False),
                ("overloaded", False),
            ):
                body = b"data: " + json.dumps({"error": error}).encode() + b"\n\n"
                worker.urllib.request.urlopen = lambda *_, **__: io.BytesIO(body)
                with self.assertRaises(RuntimeError) as got:
                    worker.stream_chat_completion("http://model", "key", "m", [], [], _NullEmitter())
                self.assertEqual(isinstance(got.exception, worker.ModelUnavailable), not final, error)
        finally:
            worker.urllib.request.urlopen = old


if __name__ == "__main__":
    unittest.main()
