#!/usr/bin/env python3
"""
yaaf Google Antigravity SDK Native Harness Worker (Apache 2.0)

Speaks the language-agnostic `yaaf.worker.v1` NDJSON protocol over stdin/stdout
and connects to yaaf's Zero-Secret Credential & MCP Proxy over Streamable HTTP.

Authentication modes (configured via harnessOverrides["antigravity-sdk"] or env):
  1. Gemini Developer API Key (default): GEMINI_API_KEY + optional GOOGLE_GEMINI_BASE_URL
     (routes through yaaf's zero-secret LLM proxy by default).
  2. Gemini Enterprise / Vertex AI Express Mode: vertex=True + api_key (VERTEX_API_KEY / GEMINI_API_KEY).
  3. Gemini Enterprise / Vertex AI Standard Mode (Service Account / ADC / Workload Identity):
     vertex=True + project + location (uses GOOGLE_APPLICATION_CREDENTIALS or GCE/GKE metadata ADC).
  4. Compat (YAAF_AGY_MODE=compat): yaaf's own loop over OpenAI-compatible HTTP. The data plane
     picks it only when the Google provider points at an endpoint that isn't Google's.
"""
from __future__ import annotations

import asyncio
import datetime
import importlib.util
import json
import os
import sys
import tempfile
import urllib.error
import urllib.parse
import urllib.request
from typing import Any, Dict, List, Optional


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
            "harness": self.runtime.get("harness", "antigravity-sdk"),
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

    def reasoning(self, text: str) -> None:
        if text:
            self.emit("reasoning.delta", {"delta": text})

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
                "harness": self.runtime.get("harness", "antigravity-sdk"),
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


class YaafMCPClient:
    """Zero-secret MCP Streamable HTTP JSON-RPC client (used in compat mode)."""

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
                "clientInfo": {"name": "yaaf-worker-antigravity", "version": "0.1.0"},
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


def _has_antigravity_sdk() -> bool:
    try:
        return importlib.util.find_spec("google.antigravity") is not None
    except Exception:
        try:
            import google.antigravity  # noqa: F401
            return True
        except Exception:
            return False


def _is_vertex_requested(overrides: Dict[str, Any]) -> bool:
    if overrides.get("vertex"):
        return True
    auth_mode = str(overrides.get("authMode") or "").strip().lower()
    if auth_mode in ("vertex-adc", "vertex-express"):
        return True
    return os.environ.get("GOOGLE_GENAI_USE_VERTEXAI", "").lower() in ("1", "true")


def _is_internal_session_token(token: str, cmd: Dict[str, Any]) -> bool:
    if not token:
        return False
    sess = str(cmd.get("sessionToken") or "").strip()
    return token.startswith("yaaf_sess_") or (bool(sess) and token == sess)


def should_use_antigravity_sdk(base_url: str, overrides: Dict[str, Any]) -> bool:
    mode = os.environ.get("YAAF_AGY_MODE", "auto").strip().lower()
    if mode == "compat":
        return False
    has_sdk = _has_antigravity_sdk()
    if mode == "sdk":
        if not has_sdk:
            raise RuntimeError(
                "The antigravity-sdk harness needs Google's google-antigravity package, which isn't installed "
                "where this agent runs. From a source checkout, run `make antigravity` (Python 3.10 or later). "
                "To use yaaf's own loop for Gemini instead, switch the agent to the google-adk harness."
            )
        return True
    if not has_sdk:
        return False
    # Always use native Antigravity SDK when Vertex AI / service account mode is configured.
    if _is_vertex_requested(overrides):
        return True
    return not base_url or "/llm/gemini" in base_url.lower() or _is_google_model_host(base_url)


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


async def run_with_antigravity_sdk(
    cmd: Dict[str, Any],
    emitter: WorkerEmitter,
    model: str,
    base_url: str,
    api_key: str,
    overrides: Dict[str, Any],
) -> tuple[str, int, int]:
    """Executes the turn through the official google-antigravity Python SDK."""
    from google.antigravity import (  # type: ignore[import-not-found]
        Agent,
        BuiltinTools,
        CapabilitiesConfig,
        GeminiAPIEndpoint,
        LocalAgentConfig,
        ModelTarget,
        VertexEndpoint,
        hooks as agy_hooks,
        types as agy_types,
    )

    use_vertex = _is_vertex_requested(overrides)
    project = str(
        overrides.get("project")
        or overrides.get("vertexProject")
        or os.environ.get("GOOGLE_CLOUD_PROJECT")
        or ""
    ).strip()
    location = str(
        overrides.get("location")
        or overrides.get("vertexLocation")
        or os.environ.get("GOOGLE_CLOUD_LOCATION")
        or "global"  # where Google serves current Gemini models; most regions don't have them
    ).strip()
    # Secrets are never read from AgentSpec harnessOverrides (which are readable by all viewers).
    vertex_api_key = str(os.environ.get("VERTEX_API_KEY") or "").strip()
    workspace_dir = str(cmd.get("workspaceDir") or "").strip()
    agent_cfg = cmd.get("agent", {}) or {}
    budgets = (agent_cfg.get("policies") or {}).get("budgets") or {}

    mcp_servers = []
    if cmd.get("mcpProxyUrl") and cmd.get("sessionToken"):
        mcp_servers.append(
            agy_types.McpStreamableHttpServer(
                name="yaaf",
                url=cmd["mcpProxyUrl"],
                headers={"Authorization": f"Bearer {cmd['sessionToken']}"},
                # A call waits while a person approves it or connects an account. The run's own
                # timeout ends a wait that is too long, so the tool call must not end first.
                timeout_seconds=int(budgets.get("sandboxTimeoutSec") or 3600) + 60,
                # Offer yaaf's tools by name instead of behind a generic lookup tool.
                force_all_tools_eager=True,
            )
        )

    # The SDK turns its own file, web, shell and subagent tools on by default. Those calls never
    # reach yaaf's proxy, so tool rules, approvals and path confinement wouldn't apply: leave them
    # off. Files go through yaaf's workspace tools instead.
    native_tools = []
    if _native_shell_allowed(agent_cfg):
        native_tools.append(BuiltinTools.RUN_COMMAND)

    # The hooks report each call and its result under the same id; the response stream doesn't
    # include results.
    @agy_hooks.pre_tool_call_decide
    async def _on_tool_call(call: Any) -> Any:
        emitter.tool_started(str(call.id or ""), str(call.name), dict(call.args or {}))
        return agy_types.HookResult(allow=True)

    # Tools that return an error skip the post-call hook. Returning None leaves the error as it is.
    @agy_hooks.on_tool_error
    async def _on_tool_error(err: Any) -> None:
        emitter.tool_result(
            str(getattr(err, "call_id", None) or ""), str(getattr(err, "tool_name", None) or ""), str(err), True
        )

    @agy_hooks.post_tool_call
    async def _on_tool_result(result: Any) -> None:
        output = result.error or result.result
        if not isinstance(output, str):
            output = json.dumps(output, default=str)
        emitter.tool_result(str(result.id or ""), str(result.name), output, bool(result.error))

    # A run is one session: the thread's history arrives with the prompt. Keep the SDK's transcript
    # and database out of the shared temp directory and remove them when the run ends.
    with tempfile.TemporaryDirectory(prefix="yaaf_agy_") as state_dir:
        config_kwargs: Dict[str, Any] = {
            "system_instructions": build_system_prompt(cmd),
            "mcp_servers": mcp_servers,
            "capabilities": CapabilitiesConfig(
                enabled_tools=native_tools,
                enable_subagents=False,
                mcp_max_output_bytes=MAX_TOOL_OUTPUT_BYTES,
            ),
            # Which tools exist is settled above, and yaaf's proxy applies the rules.
            "policies": [agy_hooks.policy.allow_all()],
            "hooks": [_on_tool_call, _on_tool_result, _on_tool_error],
            "budget_config": agy_types.BudgetConfig(max_model_calls=_max_turns(agent_cfg)),
            "save_dir": os.path.join(state_dir, "session"),
            "app_data_dir": os.path.join(state_dir, "data"),
            "workspaces": [workspace_dir or state_dir],
        }
        config_kwargs.update(
            _model_config(
                cmd, model, base_url, api_key, overrides, use_vertex, project, location, vertex_api_key,
                ModelTarget, GeminiAPIEndpoint, VertexEndpoint,
            )
        )

        text_chunks: List[str] = []
        async with Agent(LocalAgentConfig(**config_kwargs)) as agent:
            response = await agent.chat(str(cmd.get("prompt") or ""))
            async for chunk in response.chunks:
                if isinstance(chunk, agy_types.Text):
                    if chunk.text:
                        text_chunks.append(chunk.text)
                        emitter.delta(chunk.text)
                elif isinstance(chunk, agy_types.Thought):
                    emitter.reasoning(chunk.text)
            usage = response.usage_metadata
            stop_reason = str(getattr(response.stop_reason, "value", response.stop_reason) or "")

    total_in = int(getattr(usage, "prompt_token_count", None) or 0)
    total_out = int(getattr(usage, "candidates_token_count", None) or 0) + int(
        getattr(usage, "thoughts_token_count", None) or 0
    )
    emitter.cache_read_tokens += int(getattr(usage, "cached_content_token_count", None) or 0)
    if stop_reason not in ("", "UNSPECIFIED"):
        emitter.usage(total_in, total_out)
        if stop_reason == "MAX_MODEL_CALLS_EXCEEDED":
            raise RuntimeError(f"stopped after {_max_turns(agent_cfg)} model calls (policies.budgets.maxTurnsPerRun)")
        raise RuntimeError(f"the Antigravity SDK stopped the run: {stop_reason}")
    return "".join(text_chunks), total_in, total_out


# Larger results are written to a file the model has no tool to read.
MAX_TOOL_OUTPUT_BYTES = 1024 * 1024


def _max_turns(agent_cfg: Dict[str, Any]) -> int:
    return int(((agent_cfg.get("policies") or {}).get("budgets") or {}).get("maxTurnsPerRun") or 15)


def _native_shell_allowed(agent_cfg: Dict[str, Any]) -> bool:
    """Shell commands need the opt-in and no tool rules, which can't be applied to them here."""
    workspace = ((agent_cfg.get("tools") or {}).get("builtIn") or {}).get("workspace") or {}
    if not (workspace.get("enabled") and workspace.get("bash")):
        return False
    policies = agent_cfg.get("policies") or {}
    return not (
        policies.get("toolRules")
        or policies.get("allowedTools")
        or policies.get("blockedTools")
        or (policies.get("approvals") or {}).get("requireApprovalFor")
        or str(policies.get("defaultAction") or "allow") != "allow"
    )


def _model_config(
    cmd: Dict[str, Any],
    model: str,
    base_url: str,
    api_key: str,
    overrides: Dict[str, Any],
    use_vertex: bool,
    project: str,
    location: str,
    vertex_api_key: str,
    ModelTarget: Any,
    GeminiAPIEndpoint: Any,
    VertexEndpoint: Any,
) -> Dict[str, Any]:
    """The SDK's model and credential settings for Vertex AI or the Gemini API."""
    config_kwargs: Dict[str, Any] = {}
    if use_vertex:
        config_kwargs["vertex"] = True
        auth_mode = str(overrides.get("authMode") or "").strip().lower()
        if auth_mode == "vertex-express" or (not project):
            # Vertex AI Express Mode requires an explicit VERTEX_API_KEY; never forward
            # yaaf's internal proxy session token to external aiplatform.googleapis.com.
            if not vertex_api_key or _is_internal_session_token(vertex_api_key, cmd):
                raise RuntimeError(
                    "Vertex AI Express Mode requires VERTEX_API_KEY in the worker environment "
                    "(or set project for Vertex ADC); refusing to send internal session token externally"
                )
            config_kwargs["api_key"] = vertex_api_key
            endpoint = VertexEndpoint(api_key=vertex_api_key)
        else:
            # Vertex AI Standard Mode (Service Account / Application Default Credentials / Workload Identity).
            if project:
                config_kwargs["project"] = project
            if location:
                config_kwargs["location"] = location
            endpoint = VertexEndpoint(project=project or None, location=location or None)
        config_kwargs["model"] = ModelTarget(name=model, endpoint=endpoint)
    else:
        # Gemini Developer API Key (or yaaf zero-secret LLM proxy via /llm/gemini base_url).
        if _is_internal_session_token(api_key, cmd) and "/llm/" not in (base_url or "").lower():
            raise RuntimeError(
                "Refusing to transmit internal yaaf session token to non-proxy Gemini endpoint"
            )
        ep_kwargs: Dict[str, Any] = {}
        if api_key:
            config_kwargs["api_key"] = api_key
            ep_kwargs["api_key"] = api_key
        if base_url and not base_url.rstrip("/").endswith("/openai"):
            ep_kwargs["base_url"] = base_url
        config_kwargs["model"] = ModelTarget(name=model, endpoint=GeminiAPIEndpoint(**ep_kwargs))

    return config_kwargs


def stream_chat_completion(
    base_url: str,
    api_key: str,
    model: str,
    messages: List[Dict[str, Any]],
    tools: List[Dict[str, Any]],
    emitter: WorkerEmitter,
) -> tuple[str, List[Dict[str, Any]], int, int]:
    """Compat fallback using OpenAI/Gemini-compatible /chat/completions SSE."""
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
        raise RuntimeError(f"HTTP {exc.code} {exc.reason}: {detail}" if detail else f"HTTP {exc.code} {exc.reason}") from exc

    with resp_ctx as resp:
        for raw_line in resp:
            line = raw_line.decode("utf-8", errors="replace").strip()
            if not line.startswith("data:"):
                continue
            data_str = line[5:].strip()
            if not data_str or data_str == "[DONE]":
                continue
            chunk = json.loads(data_str)
            usage = chunk.get("usage")
            if isinstance(usage, dict):
                in_tokens = int(usage.get("prompt_tokens", in_tokens) or 0)
                out_tokens = int(usage.get("completion_tokens", out_tokens) or 0)
                cached = int((usage.get("prompt_tokens_details") or {}).get("cached_tokens") or 0)
            choices = chunk.get("choices") or []
            if not choices:
                continue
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
                    {"id": tc_id or f"call_agy_{idx}", "type": "function", "function": {"name": "", "arguments": ""}},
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

    ordered_calls = [tool_calls_by_idx[i] for i in sorted(tool_calls_by_idx.keys())]
    emitter.cache_read_tokens += cached
    return "".join(text_chunks), ordered_calls, in_tokens, out_tokens


def save_native_state(path: Optional[str], state: Dict[str, Any]) -> None:
    if not path:
        return
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as f:
        json.dump(state, f, indent=2)


def read_start_run() -> Dict[str, Any]:
    for line in sys.stdin:
        s = line.strip()
        if not s:
            continue
        cmd = json.loads(s)
        if cmd.get("type") == "start_run" and cmd.get("startRun"):
            for k, v in (cmd["startRun"].get("providerEnv") or {}).items():
                if not os.environ.get(k):
                    os.environ[k] = str(v)
            return cmd["startRun"]
    raise RuntimeError("stdin closed without start_run command")


def main() -> None:
    cmd = read_start_run()
    emitter = WorkerEmitter(cmd)

    try:
        agent = cmd.get("agent", {})
        runtime = agent.get("runtime", {})
        model = runtime.get("model") or "gemini-4-neon"
        overrides = (runtime.get("harnessOverrides") or {}).get("antigravity-sdk") or {}
        sdk_base_url = (
            runtime.get("providerBaseUrl")
            or os.environ.get("GOOGLE_GEMINI_BASE_URL")
            or os.environ.get("GOOGLE_ADK_BASE_URL")
            or os.environ.get("OPENAI_BASE_URL")
            or "https://generativelanguage.googleapis.com"
        )
        compat_base_url = (
            runtime.get("providerBaseUrl")
            or os.environ.get("GOOGLE_ADK_BASE_URL")
            or os.environ.get("OPENAI_BASE_URL")
            or "https://generativelanguage.googleapis.com/v1beta/openai"
        )
        api_key = (
            os.environ.get("GEMINI_API_KEY")
            or os.environ.get("GOOGLE_API_KEY")
            or os.environ.get("VERTEX_API_KEY")
            or os.environ.get("OPENAI_API_KEY")
            or ""
        )

        if should_use_antigravity_sdk(sdk_base_url, overrides):
            final_text, total_in, total_out = asyncio.run(
                run_with_antigravity_sdk(cmd, emitter, model, sdk_base_url, api_key, overrides)
            )
            emitter.usage(total_in, total_out)
            save_native_state(
                cmd.get("nativeStatePath"),
                {
                    "workerLanguage": "python",
                    "engine": "google-antigravity",
                    "harness": runtime.get("harness", "antigravity-sdk"),
                    "model": model,
                    "vertex": _is_vertex_requested(overrides),
                },
            )
            emitter.completed(final_text)
            return

        base_url = compat_base_url

        mcp = YaafMCPClient(cmd["mcpProxyUrl"], cmd["sessionToken"])
        mcp.initialize()
        mcp_tools = mcp.list_tools()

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

        messages: List[Dict[str, Any]] = [
            {"role": "system", "content": build_system_prompt(cmd)},
            {"role": "user", "content": cmd.get("prompt", "")},
        ]

        max_turns = _max_turns(agent)
        final_text = ""
        total_in = 0
        total_out = 0

        for _ in range(max_turns):
            text, tool_calls, tin, tout = stream_chat_completion(
                base_url, api_key or "yaaf-antigravity-sim-key", model, messages, openai_tools, emitter
            )
            total_in += tin
            total_out += tout
            emitter.usage(total_in, total_out, final=False)
            if not tool_calls:
                final_text = text
                break

            messages.append({"role": "assistant", "content": text or None, "tool_calls": tool_calls})
            for tc in tool_calls:
                call_id = tc["id"]
                fn_name = tc["function"]["name"]
                raw_args = tc["function"].get("arguments") or "{}"
                try:
                    parsed_args = json.loads(raw_args)
                except Exception:
                    parsed_args = {}
                emitter.tool_started(call_id, fn_name, parsed_args)
                out_text, is_err = mcp.call_tool(fn_name, parsed_args)
                emitter.tool_result(call_id, fn_name, out_text, is_err)
                messages.append(
                    {
                        "role": "tool",
                        "tool_call_id": call_id,
                        "name": fn_name,
                        "content": out_text,
                    }
                )

        emitter.usage(total_in, total_out)
        save_native_state(
            cmd.get("nativeStatePath"),
            {
                "workerLanguage": "python",
                "engine": "antigravity-compat",
                "harness": runtime.get("harness", "antigravity-sdk"),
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
