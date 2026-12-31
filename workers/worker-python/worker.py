#!/usr/bin/env python3
"""
yaaf Python Native Harness Worker (Apache 2.0)

Speaks the exact language-agnostic `yaaf.worker.v1` NDJSON protocol over stdin/stdout
and connects to the Go Zero-Secret Credential & MCP Proxy over Streamable HTTP.

Supports:
  - Google ADK (`google-adk`) when installed & targeting live Gemini APIs
  - Streaming OpenAI-compatible / Gemini OpenAI-compat wire protocol (stdlib, zero extra deps)
    so polyglot E2E tests and OSS/Gemini endpoints run reliably on any Python 3.9+ host.
"""
from __future__ import annotations

import asyncio
import datetime
import http.client
import importlib.util
import inspect
import json
import keyword
import os
import re
import sys
import urllib.error
import urllib.parse
import urllib.request
from typing import Any, Callable, Dict, List, Optional

from longrun import ModelUnavailable, run_long


class WorkerEmitter:
    def __init__(self, cmd: Dict[str, Any]) -> None:
        self.cmd = cmd
        self.agent = cmd.get("agent", {})
        self.runtime = self.agent.get("runtime", {})
        self.meta = self.agent.get("metadata", {})
        # Input tokens the provider served from its prompt cache, over the whole run.
        self.cache_read_tokens = 0

    def emit(self, ev_type: str, payload: Optional[Dict[str, Any]] = None) -> None:
        ev = {
            "runId": self.cmd.get("runId", ""),
            "threadId": self.cmd.get("threadId", ""),
            "agentId": self.meta.get("id", ""),
            "harness": self.runtime.get("harness", "google-adk"),
            "model": self.runtime.get("model", ""),
            "type": ev_type,
            "timestamp": datetime.datetime.now(datetime.timezone.utc).isoformat(),
        }
        if payload is not None:
            ev["payload"] = payload
        sys.stdout.write(json.dumps(ev) + "\n")
        sys.stdout.flush()

    def delta(self, text: str) -> None:
        if text:
            self.emit("message.delta", {"delta": text})

    def tool_started(self, call_id: str, tool_name: str, args: Dict[str, Any]) -> None:
        self.emit("tool.call.started", {"callId": call_id, "toolName": tool_name, "args": args})

    def tool_result(self, call_id: str, tool_name: str, output: str, is_error: bool) -> None:
        self.emit(
            "tool.call.result",
            {"callId": call_id, "toolName": tool_name, "output": output, "isError": is_error},
        )

    def usage(self, input_tokens: int, output_tokens: int, final: bool = True) -> None:
        """Reports the run's token counts so far. The control plane adds usage.metrics
        events up, so each one carries only the increase. Called after each model call
        with final=False, so a run that is stopped still has its tokens counted."""
        sent = getattr(self, "_usage_sent", None)
        was = sent or (0, 0, 0)
        totals = (int(input_tokens or 0), int(output_tokens or 0), int(self.cache_read_tokens or 0))
        more = tuple(max(0, t - w) for t, w in zip(totals, was))
        # A finished run always has one usage event, even with no tokens.
        if not any(more) and (not final or sent is not None):
            return
        self._usage_sent = tuple(w + m for w, m in zip(was, more))
        self.emit(
            "usage.metrics",
            {
                "inputTokens": more[0],
                "outputTokens": more[1],
                **({"cacheReadTokens": more[2]} if more[2] else {}),
                "harness": self.runtime.get("harness", "google-adk"),
                "model": self.runtime.get("model", ""),
            },
        )

    def completed(self, final_text: str) -> None:
        self.emit("message.completed", {"text": final_text})
        self.emit(
            "run.completed",
            {
                "finalText": final_text,
                "nativeStatePath": self.cmd.get("nativeStatePath", ""),
            },
        )

    def failed(self, err: Exception) -> None:
        self.emit("run.failed", {"error": str(err)})


class Quiet:
    """Counts the tokens of an emitter without passing on what the model writes."""

    def __init__(self, emitter: WorkerEmitter) -> None:
        self.__dict__["emitter"] = emitter

    def delta(self, text: str) -> None:
        pass

    def __getattr__(self, name: str) -> Any:
        return getattr(self.emitter, name)

    def __setattr__(self, name: str, value: Any) -> None:
        setattr(self.emitter, name, value)


class YaafMCPClient:
    """Zero-secret MCP Streamable HTTP JSON-RPC client."""

    def __init__(self, proxy_url: str, session_token: str) -> None:
        self.proxy_url = proxy_url
        self.session_token = session_token
        self.rpc_id = 1

    def _rpc(self, method: str, params: Optional[Dict[str, Any]] = None) -> Dict[str, Any]:
        payload: Dict[str, Any] = {"jsonrpc": "2.0", "id": self.rpc_id, "method": method}
        self.rpc_id += 1
        if params is not None:
            payload["params"] = params

        req = urllib.request.Request(
            self.proxy_url,
            data=json.dumps(payload).encode("utf-8"),
            headers={
                "Content-Type": "application/json",
                "Authorization": f"Bearer {self.session_token}",
            },
            method="POST",
        )
        with urllib.request.urlopen(req, timeout=180) as resp:
            body = json.loads(resp.read().decode("utf-8"))
        if "error" in body and body["error"]:
            raise RuntimeError(f"MCP proxy error: {body['error'].get('message', 'unknown')}")
        return body.get("result", {})

    def initialize(self) -> None:
        self._rpc(
            "initialize",
            {
                "protocolVersion": "2025-03-26",
                "clientInfo": {"name": "yaaf-worker-python", "version": "0.1.0"},
                "capabilities": {},
            },
        )

    def list_tools(self) -> List[Dict[str, Any]]:
        res = self._rpc("tools/list")
        return res.get("tools") or []

    def call_tool(self, name: str, args: Dict[str, Any]) -> tuple[str, bool]:
        res = self._rpc("tools/call", {"name": name, "arguments": args})
        content = res.get("content", [])
        text = "\n".join(c.get("text", "") for c in content if isinstance(c, dict))
        return text, bool(res.get("isError", False))


def build_system_prompt(cmd: Dict[str, Any]) -> str:
    agent = cmd.get("agent", {})
    instructions = agent.get("instructions", {})
    parts: List[str] = []

    system = (instructions.get("system") or "").strip()
    if system:
        parts.append(system)

    skills = instructions.get("skills") or []
    if skills:
        blocks = [f"### Skill: {s.get('name', '')}\n{s.get('content') or s.get('description') or ''}" for s in skills]
        parts.append("## Installed Skills\n" + "\n\n".join(blocks))

    handoff = cmd.get("handoff")
    if handoff and handoff.get("messages"):
        from_h = handoff.get("fromHarness", "")
        cur_h = agent.get("runtime", {}).get("harness", "")
        header = (
            f"## Portable Handoff Context (switched from {from_h} to {cur_h})"
            if from_h and from_h != cur_h
            else "## Prior Conversation History"
        )
        lines = [f"[{m.get('role', 'user')}]: {m.get('content', '')}" for m in handoff["messages"]]
        parts.append(header + "\n" + "\n".join(lines))

    return "\n\n".join(parts)


def _lines(resp: Any) -> Any:
    try:
        yield from resp
    except (OSError, http.client.HTTPException) as exc:
        raise ModelUnavailable(f"The connection to the model was lost: {exc}") from exc


def _passes(status: int) -> bool:
    """Whether another try can help."""
    return status in (408, 409, 425, 429) or status >= 500


def _stream_error(error: Any) -> RuntimeError:
    """An error that came after the response had begun, so without a status of its own."""
    fields = error if isinstance(error, dict) else {}
    code, text = fields.get("code"), json.dumps(error)
    status = f"HTTP {code}: " if isinstance(code, int) else ""
    final = "insufficient_quota" in text or fields.get("type") in ("invalid_request_error", "authentication_error", "permission_error")
    final = final or code == "invalid_api_key" or (isinstance(code, int) and not _passes(code))
    return (RuntimeError if final else ModelUnavailable)(f"{status}The model stopped with an error: {text[:1000]}")


def stream_chat_completion(
    base_url: str,
    api_key: str,
    model: str,
    messages: List[Dict[str, Any]],
    tools: List[Dict[str, Any]],
    emitter: WorkerEmitter,
) -> tuple[str, List[Dict[str, Any]], int, int, bool]:
    """Calls OpenAI/Gemini-compatible /chat/completions with SSE streaming. Returns the text,
    the tool calls, the tokens read and written, and whether the response got too long."""
    endpoint = base_url.rstrip("/") + "/chat/completions"
    body: Dict[str, Any] = {
        "model": model,
        "messages": messages,
        "stream": True,
        "stream_options": {"include_usage": True},
    }
    if tools:
        body["tools"] = tools

    req = urllib.request.Request(
        endpoint,
        data=json.dumps(body).encode("utf-8"),
        headers={
            "Content-Type": "application/json",
            "Authorization": f"Bearer {api_key}",
            "Accept": "text/event-stream",
        },
        method="POST",
    )

    text_chunks: List[str] = []
    tool_calls_by_idx: Dict[int, Dict[str, Any]] = {}
    id_to_idx: Dict[str, int] = {}
    last_idx: Optional[int] = None
    in_tokens = 0
    cached = 0
    out_tokens = 0

    try:
        resp_ctx = urllib.request.urlopen(req, timeout=180)
    except urllib.error.HTTPError as exc:
        detail = ""
        try:
            detail = exc.read().decode("utf-8", errors="replace").strip()
        except Exception:
            detail = str(exc.reason)
        if len(detail) > 1000:
            detail = detail[:1000] + "..."
        text = f"HTTP {exc.code} {exc.reason}: {detail}" if detail else f"HTTP {exc.code} {exc.reason}"
        if not _passes(exc.code) or "insufficient_quota" in detail:
            raise RuntimeError(text) from exc
        after = exc.headers.get("Retry-After") or ""
        raise ModelUnavailable(text, float(after) if after.isdigit() else 0) from exc
    except OSError as exc:
        raise ModelUnavailable(f"The model can't be reached: {exc}") from exc

    ended = False
    finish = None
    with resp_ctx as resp:
        for raw_line in _lines(resp):
            line = raw_line.decode("utf-8", errors="replace").strip()
            if not line.startswith("data:"):
                continue
            data_str = line[5:].strip()
            ended = ended or data_str == "[DONE]"
            if not data_str or data_str == "[DONE]":
                continue
            try:
                chunk = json.loads(data_str)
            except ValueError as exc:
                raise ModelUnavailable(f"The model sent something that is not JSON: {data_str[:200]}") from exc
            if chunk.get("error"):
                raise _stream_error(chunk["error"])
            usage = chunk.get("usage")
            if isinstance(usage, dict):
                in_tokens = int(usage.get("prompt_tokens", in_tokens) or 0)
                out_tokens = int(usage.get("completion_tokens", out_tokens) or 0)
                cached = int((usage.get("prompt_tokens_details") or {}).get("cached_tokens") or 0)
            choices = chunk.get("choices") or []
            if not choices:
                continue
            finish = choices[0].get("finish_reason") or finish
            delta = choices[0].get("delta") or {}
            content = delta.get("content")
            if isinstance(content, str) and content:
                text_chunks.append(content)
                emitter.delta(content)
            for tc in delta.get("tool_calls") or []:
                tc_id = tc.get("id")
                if tc.get("index") is not None:
                    idx = int(tc["index"])
                elif tc_id and tc_id in id_to_idx:
                    idx = id_to_idx[tc_id]
                elif tc_id:
                    idx = max(tool_calls_by_idx.keys(), default=-1) + 1
                else:
                    idx = last_idx if last_idx is not None else 0
                if tc_id:
                    id_to_idx[tc_id] = idx
                last_idx = idx
                entry = tool_calls_by_idx.setdefault(
                    idx,
                    {"id": tc_id or f"call_py_{idx}", "type": "function", "function": {"name": "", "arguments": ""}},
                )
                if tc_id:
                    entry["id"] = tc_id
                if tc.get("extra_content") is not None:
                    entry["extra_content"] = tc["extra_content"]
                fn = tc.get("function") or {}
                if fn.get("name"):
                    entry["function"]["name"] += fn["name"]
                if fn.get("arguments"):
                    entry["function"]["arguments"] += fn["arguments"]

    if not ended and not finish:
        raise ModelUnavailable("The model's response was cut off")
    ordered_calls = [tool_calls_by_idx[i] for i in sorted(tool_calls_by_idx.keys())]
    emitter.cache_read_tokens += cached
    return "".join(text_chunks), ordered_calls, in_tokens, out_tokens, finish == "length"


def run_tools(
    tool_calls: List[Dict[str, Any]],
    mcp: YaafMCPClient,
    emitter: WorkerEmitter,
    running: Callable[[str, Dict[str, Any]], None] = lambda name, args: None,
) -> List[Dict[str, Any]]:
    """Runs what the model asked for. Returns the messages with the results."""
    results: List[Dict[str, Any]] = []
    for tc in tool_calls:
        name = tc["function"]["name"]
        said = tc["function"].get("arguments") or "{}"
        try:
            args = json.loads(said)
        except ValueError:
            args = None
        if not isinstance(args, dict):
            # Some models refuse a history with arguments that are not JSON.
            tc["function"]["arguments"] = "{}"
            emitter.tool_started(tc["id"], name, {})
            text, is_err = f"The tool did not run, because its arguments were not a JSON object: {said[:2000]}", True
        else:
            emitter.tool_started(tc["id"], name, args)
            running(name, args)
            try:
                text, is_err = mcp.call_tool(name, args)
            except (RuntimeError, OSError, ValueError, http.client.HTTPException) as exc:
                text, is_err = f"The tool failed: {exc}", True
        emitter.tool_result(tc["id"], name, text, is_err)
        results.append({"role": "tool", "tool_call_id": tc["id"], "name": name, "content": text})
    return results


def save_native_state(path: Optional[str], state: Dict[str, Any]) -> None:
    if not path:
        return
    os.makedirs(os.path.dirname(path), exist_ok=True)
    # Never half written: the sandbox can be lost, or its files copied, at any moment.
    with open(path + ".tmp", "w", encoding="utf-8") as f:
        json.dump(state, f, indent=2)
    os.replace(path + ".tmp", path)


def read_start_run() -> Dict[str, Any]:
    for line in sys.stdin:
        s = line.strip()
        if not s:
            continue
        cmd = json.loads(s)
        if cmd.get("type") == "start_run" and cmd.get("startRun"):
            # Drivers keep secrets (the run's session token) out of pod specs and
            # command lines; fill in what the sandbox environment does not set.
            for k, v in (cmd["startRun"].get("providerEnv") or {}).items():
                if not os.environ.get(k):
                    os.environ[k] = str(v)
            return cmd["startRun"]
    raise RuntimeError("stdin closed without start_run command")


def _has_google_adk() -> bool:
    try:
        return importlib.util.find_spec("google.adk.agents") is not None
    except Exception:
        try:
            import google.adk.agents  # noqa: F401
            return True
        except Exception:
            return False


def should_use_google_adk(base_url: str) -> bool:
    """Selects native Google ADK (google-adk) when installed and appropriate."""
    mode = os.environ.get("YAAF_ADK_MODE", "auto").strip().lower()
    if mode == "compat":
        return False
    has_adk = _has_google_adk()
    if mode == "adk":
        if not has_adk:
            raise RuntimeError("YAAF_ADK_MODE=adk requested but google-adk is not installed")
        if not _is_direct_google_endpoint(base_url):
            # The run goes through yaaf's LLM proxy (an OpenAI-compatible
            # endpoint with a session token, not a Google key). google-adk would
            # call Google directly, bypassing the proxy's spend and governance
            # accounting, and fail with the session token. Use the proxied path.
            print(
                "yaaf worker: YAAF_ADK_MODE=adk ignored: this run's model endpoint is the yaaf LLM proxy, "
                "which native google-adk cannot use; running through the OpenAI-compatible proxy instead.",
                file=sys.stderr,
            )
            return False
        return True
    if not has_adk:
        return False
    # Auto mode: use native Google ADK only when talking to Google's Gemini/Vertex
    # endpoints directly (no yaaf proxy in between).
    return _is_direct_google_endpoint(base_url)


def _is_direct_google_endpoint(base_url: str) -> bool:
    return not base_url or _is_google_model_host(base_url)


def _is_google_model_host(base_url: str) -> bool:
    """Whether a URL's host is Google's Gemini API or Vertex AI (also a regional one)."""
    url = base_url if "://" in base_url else "//" + base_url
    try:
        host = urllib.parse.urlsplit(url).hostname or ""
    except ValueError:
        return False
    return host in ("generativelanguage.googleapis.com", "aiplatform.googleapis.com") or host.endswith(
        ("-aiplatform.googleapis.com", ".aiplatform.googleapis.com")
    )


def _json_schema_to_py_type(schema: Dict[str, Any]) -> Any:
    t = (schema or {}).get("type", "string")
    if t == "integer":
        return int
    if t == "number":
        return float
    if t == "boolean":
        return bool
    if t == "array":
        return list
    if t == "object":
        return dict
    return str


def make_adk_mcp_tool(
    tool_spec: Dict[str, Any],
    mcp: YaafMCPClient,
    emitter: WorkerEmitter,
) -> Callable[..., str]:
    """Wraps a zero-secret yaaf MCP tool as a typed Python callable for google.adk.agents.LlmAgent."""
    tool_name = str(tool_spec.get("name") or "mcp_tool")
    safe_fn_name = re.sub(r"[^a-zA-Z0-9_]", "_", tool_name)
    if not safe_fn_name or safe_fn_name[0].isdigit():
        safe_fn_name = "tool_" + safe_fn_name
    schema = tool_spec.get("inputSchema") or {}
    props: Dict[str, Any] = schema.get("properties") or {}
    required = set(schema.get("required") or [])
    call_counter = {"n": 0}

    # MCP property names need not be Python identifiers ("from", "max-results").
    # Give each a safe, unique parameter name and map it back when calling.
    py_to_mcp: Dict[str, str] = {}
    for key in props:
        py_name = re.sub(r"[^a-zA-Z0-9_]", "_", str(key))
        if not py_name or py_name[0].isdigit():
            py_name = "p_" + py_name
        if keyword.iskeyword(py_name) or keyword.issoftkeyword(py_name):
            py_name = py_name + "_"
        base, n = py_name, 2
        while py_name in py_to_mcp:
            py_name = f"{base}_{n}"
            n += 1
        py_to_mcp[py_name] = key
    mcp_to_py = {v: k for k, v in py_to_mcp.items()}

    def _invoke(**kwargs: Any) -> str:
        call_counter["n"] += 1
        call_id = f"adk_{safe_fn_name}_{call_counter['n']}"
        args = {py_to_mcp.get(k, k): v for k, v in kwargs.items() if v is not None}
        emitter.tool_started(call_id, tool_name, args)
        out_text, is_err = mcp.call_tool(tool_name, args)
        emitter.tool_result(call_id, tool_name, out_text, is_err)
        if is_err:
            return f"ERROR: {out_text}"
        return out_text

    params: List[inspect.Parameter] = []
    annotations: Dict[str, Any] = {"return": str}
    # Required parameters first, optional parameters with default=None second.
    ordered_keys = [k for k in props if k in required] + [k for k in props if k not in required]
    for key in ordered_keys:
        py_name = mcp_to_py[key]
        py_type = _json_schema_to_py_type(props.get(key) or {})
        annotations[py_name] = py_type if key in required else Optional[py_type]
        default = inspect.Parameter.empty if key in required else None
        params.append(
            inspect.Parameter(
                name=py_name,
                kind=inspect.Parameter.POSITIONAL_OR_KEYWORD,
                default=default,
                annotation=annotations[py_name],
            )
        )

    _invoke.__name__ = safe_fn_name
    _invoke.__qualname__ = safe_fn_name
    _invoke.__doc__ = str(tool_spec.get("description") or f"Invoke yaaf MCP tool {tool_name}")
    _invoke.__annotations__ = annotations
    _invoke.__signature__ = inspect.Signature(parameters=params, return_annotation=str)  # type: ignore[attr-defined]
    return _invoke


async def run_with_google_adk(
    cmd: Dict[str, Any],
    emitter: WorkerEmitter,
    mcp: YaafMCPClient,
    mcp_tools: List[Dict[str, Any]],
    model: str,
    api_key: str,
) -> tuple[str, int, int, int]:
    """Executes the turn through native google-adk (LlmAgent + Runner + InMemorySessionService)."""
    if api_key and not os.environ.get("GOOGLE_API_KEY"):
        os.environ["GOOGLE_API_KEY"] = api_key
    if api_key and not os.environ.get("GEMINI_API_KEY"):
        os.environ["GEMINI_API_KEY"] = api_key

    from google.adk.agents import LlmAgent  # type: ignore[import-not-found]
    from google.adk.runners import Runner  # type: ignore[import-not-found]
    from google.adk.sessions import InMemorySessionService  # type: ignore[import-not-found]
    from google.genai import types as genai_types  # type: ignore[import-not-found]

    agent_meta = cmd.get("agent", {}).get("metadata", {})
    raw_name = str(agent_meta.get("name") or agent_meta.get("id") or "yaaf_agent")
    safe_agent_name = re.sub(r"[^a-zA-Z0-9_]", "_", raw_name)
    if not safe_agent_name or not safe_agent_name[0].isalpha():
        safe_agent_name = "yaaf_" + safe_agent_name

    adk_tools = [make_adk_mcp_tool(t, mcp, emitter) for t in mcp_tools]
    adk_agent = LlmAgent(
        name=safe_agent_name,
        model=model,
        instruction=build_system_prompt(cmd),
        tools=adk_tools,
    )

    session_service = InMemorySessionService()
    app_name = "yaaf"
    user_id = str(cmd.get("endUserId") or "yaaf-user")
    session_id = str(cmd.get("threadId") or cmd.get("runId") or "yaaf-session")
    create_res = session_service.create_session(app_name=app_name, user_id=user_id, session_id=session_id)
    if inspect.isawaitable(create_res):
        await create_res

    runner = Runner(agent=adk_agent, app_name=app_name, session_service=session_service)
    new_message = genai_types.Content(
        role="user",
        parts=[genai_types.Part(text=str(cmd.get("prompt") or ""))],
    )

    streamed_chunks: List[str] = []
    final_text = ""
    total_in = 0
    total_out = 0
    event_count = 0

    async for event in runner.run_async(user_id=user_id, session_id=session_id, new_message=new_message):
        event_count += 1
        usage = getattr(event, "usage_metadata", None)
        if usage is not None:
            total_in += int(getattr(usage, "prompt_token_count", 0) or 0)
            total_out += int(getattr(usage, "candidates_token_count", 0) or 0)
            emitter.cache_read_tokens += int(getattr(usage, "cached_content_token_count", 0) or 0)
            emitter.usage(total_in, total_out, final=False)

        content = getattr(event, "content", None)
        parts = getattr(content, "parts", None) if content is not None else None
        if not parts:
            continue
        chunk_text = "".join(str(getattr(p, "text", "") or "") for p in parts)
        if not chunk_text:
            continue

        is_partial = bool(getattr(event, "partial", False))
        is_final_fn = getattr(event, "is_final_response", None)
        is_final = bool(is_final_fn()) if callable(is_final_fn) else not is_partial

        if is_partial:
            streamed_chunks.append(chunk_text)
            emitter.delta(chunk_text)
        elif is_final:
            # Avoid duplicating text if streaming partial chunks already emitted the full reply.
            accumulated = "".join(streamed_chunks)
            if not accumulated:
                emitter.delta(chunk_text)
                final_text = chunk_text
            else:
                final_text = chunk_text if len(chunk_text) >= len(accumulated) else accumulated

    if not final_text:
        final_text = "".join(streamed_chunks)
    return final_text, total_in, total_out, event_count


def main() -> None:
    cmd = read_start_run()
    emitter = WorkerEmitter(cmd)

    try:
        agent = cmd.get("agent", {})
        runtime = agent.get("runtime", {})
        model = runtime.get("model") or "gemini-2.5-flash"
        base_url = (
            runtime.get("providerBaseUrl")
            or os.environ.get("GOOGLE_ADK_BASE_URL")
            or os.environ.get("OPENAI_BASE_URL")
            or "https://generativelanguage.googleapis.com/v1beta/openai"
        )
        api_key = (
            os.environ.get("GEMINI_API_KEY")
            or os.environ.get("GOOGLE_API_KEY")
            or os.environ.get("OPENAI_API_KEY")
            or "yaaf-python-sim-key"
        )

        mcp = YaafMCPClient(cmd["mcpProxyUrl"], cmd["sessionToken"])
        mcp.initialize()
        mcp_tools = mcp.list_tools()

        # A long-running run needs the loop below, whose history can be saved after each step.
        if not runtime.get("longRunning") and should_use_google_adk(base_url):
            final_text, total_in, total_out, event_count = asyncio.run(
                run_with_google_adk(cmd, emitter, mcp, mcp_tools, model, api_key)
            )
            emitter.usage(total_in, total_out)
            save_native_state(
                cmd.get("nativeStatePath"),
                {
                    "workerLanguage": "python",
                    "engine": "google-adk",
                    "harness": runtime.get("harness", "google-adk"),
                    "model": model,
                    "eventCount": event_count,
                },
            )
            emitter.completed(final_text)
            return

        openai_tools = [
            {
                "type": "function",
                "function": {
                    "name": t["name"],
                    "description": t.get("description") or t["name"],
                    "parameters": t.get("inputSchema") or {"type": "object", "properties": {}},
                },
            }
            for t in mcp_tools
        ]

        if runtime.get("longRunning"):

            def ask(history: List[Dict[str, Any]], tools: List[Dict[str, Any]], out: Any):
                text, calls, tin, tout, cut = stream_chat_completion(base_url, api_key, model, history, tools, out)
                spent[0] += tin
                spent[1] += tout
                emitter.usage(spent[0], spent[1], final=False)
                return text, calls, tin, cut

            def step(system, history, running):
                start = [{"role": "system", "content": system}] if system else []
                text, calls, tin, cut = ask(start + history, openai_tools, emitter)
                if not calls:
                    return history + [{"role": "assistant", "content": text}], text, tin, cut
                said = {"role": "assistant", "content": text or None, "tool_calls": calls}
                return history + [said] + run_tools(calls, mcp, emitter, running), None, tin, False

            spent = [0, 0]
            run_long(
                cmd,
                emitter,
                step,
                lambda prompt: ask([{"role": "user", "content": prompt}], [], Quiet(emitter))[0],
                build_system_prompt,
                save_native_state,
            )
            emitter.usage(spent[0], spent[1])
            return

        messages: List[Dict[str, Any]] = [
            {"role": "system", "content": build_system_prompt(cmd)},
            {"role": "user", "content": cmd.get("prompt", "")},
        ]

        max_turns = int((agent.get("policies", {}).get("budgets") or {}).get("maxTurnsPerRun") or 15)
        final_text = ""
        total_in = 0
        total_out = 0

        for _ in range(max_turns):
            text, tool_calls, tin, tout, _ = stream_chat_completion(
                base_url, api_key, model, messages, openai_tools, emitter
            )
            total_in += tin
            total_out += tout
            emitter.usage(total_in, total_out, final=False)
            if not tool_calls:
                final_text = text
                break

            messages.append({"role": "assistant", "content": text or None, "tool_calls": tool_calls})
            messages.extend(run_tools(tool_calls, mcp, emitter))

        emitter.usage(total_in, total_out)
        save_native_state(
            cmd.get("nativeStatePath"),
            {
                "workerLanguage": "python",
                "harness": runtime.get("harness", "google-adk"),
                "model": model,
                "messageCount": len(messages),
            },
        )
        emitter.completed(final_text)
    except Exception as exc:
        emitter.failed(exc)
        sys.exit(1)


if __name__ == "__main__":
    main()
