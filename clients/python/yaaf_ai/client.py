from __future__ import annotations

import hashlib
import hmac
import json
import socket
import time
import urllib.error
import urllib.parse
import urllib.request
from typing import Any, Dict, Iterator, List, Optional


_RUN_ENDED = ("run.completed", "run.failed", "run.cancelled")

class YaafError(Exception):
    """An error answer from the control plane."""

    def __init__(self, status: int, message: str, body: Any = None):
        super().__init__(f"{status}: {message}")
        self.status = status
        self.message = message
        self.body = body


def _q(value: str) -> str:
    return urllib.parse.quote(value, safe="")


def _account(value: str) -> str:
    """Refuse an empty id, which would mean the user without an account."""
    if not value:
        raise ValueError("account_id is empty: leave it out for a user without an account")
    return value


def _list(body: Any, key: str) -> List[Dict[str, Any]]:
    """Return body[key] as a list: a missing key, a null or an empty body all read as []."""
    if not isinstance(body, dict):
        return []
    return body.get(key) or []


def _http_error(e: urllib.error.HTTPError) -> YaafError:
    try:
        raw = e.read() or b""
    except Exception:  # the error body itself may be unreadable
        raw = b""
    try:
        parsed = json.loads(raw or b"{}")
    except ValueError:
        parsed = None
    msg = parsed.get("error") if isinstance(parsed, dict) else None
    return YaafError(e.code, msg or raw.decode(errors="replace") or str(e.reason), parsed)


# The server sends a stream heartbeat every 15 seconds; a single timeout used
# for both connecting and reading must comfortably outlast it.
_MIN_FALLBACK_STREAM_TIMEOUT = 30.0

# Whether this Python's responses expose the socket _set_read_timeout needs;
# None until the first stream finds out.
_socket_timeout_supported: Optional[bool] = None


def _set_read_timeout(resp: Any, seconds: Optional[float]) -> bool:
    """Switch an open response's socket from the connect timeout to the read timeout.

    Returns False when the socket can't be reached (it relies on private
    attributes of http.client) or refuses the new timeout.
    """
    sock = getattr(getattr(getattr(resp, "fp", None), "raw", None), "_sock", None)
    if sock is None:
        return False
    try:
        sock.settimeout(seconds)
    except (OSError, ValueError, AttributeError):
        return False
    return True


def _fallback_stream_timeout(read_timeout: Optional[float]) -> Optional[float]:
    """One timeout for connect and reads when the read timeout can't be set separately."""
    if read_timeout is None:
        return None
    return max(read_timeout, _MIN_FALLBACK_STREAM_TIMEOUT)


class YaafClient:
    """A small, dependency-free client for the yaaf API.

    Pass ``api_key`` for server-side use, or ``token`` (an end-user JWT) to act
    as one of your users. With neither, requests act as the local admin of a
    control plane running without enforced auth.

    Streams use their own timeouts: ``stream_connect_timeout`` for opening the
    connection and ``stream_read_timeout`` for the longest silence allowed
    between bytes. The server sends a heartbeat every 15 seconds, so a stream
    that stays silent for longer than the read timeout is treated as dead.
    """

    def __init__(self, base_url: str, api_key: Optional[str] = None, token: Optional[str] = None, timeout: float = 30.0,
                 stream_connect_timeout: float = 10.0, stream_read_timeout: float = 300.0):
        self.base_url = base_url.rstrip("/")
        self.api_key = api_key
        self.token = token
        self.timeout = timeout
        self.stream_connect_timeout = stream_connect_timeout
        self.stream_read_timeout = stream_read_timeout

    # -- transport -------------------------------------------------------

    def _headers(self) -> Dict[str, str]:
        h = {"Accept": "application/json", "User-Agent": "yaaf-python/0.1"}
        if self.token:
            h["Authorization"] = "Bearer " + self.token
        elif self.api_key:
            h["X-Yaaf-API-Key"] = self.api_key
        return h

    def request(self, method: str, path: str, body: Any = None, query: Optional[Dict[str, Any]] = None) -> Any:
        url = self.base_url + path
        if query:
            q = {k: v for k, v in query.items() if v is not None and v != ""}
            if q:
                url += "?" + urllib.parse.urlencode(q)
        data = None
        headers = self._headers()
        if body is not None:
            data = json.dumps(body).encode()
            headers["Content-Type"] = "application/json"
        req = urllib.request.Request(url, data=data, method=method, headers=headers)
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                raw = resp.read()
        except urllib.error.HTTPError as e:
            raise _http_error(e) from None
        if not raw:
            return None
        return json.loads(raw)

    # -- agents ----------------------------------------------------------

    def list_agents(self) -> List[Dict[str, Any]]:
        return _list(self.request("GET", "/v1/agents"), "agents")

    def get_agent(self, agent_id: str) -> Dict[str, Any]:
        return self.request("GET", f"/v1/agents/{_q(agent_id)}")

    def create_agent(self, spec: Dict[str, Any]) -> Dict[str, Any]:
        """Create an agent: version 1, deployed to dev."""
        return self.request("POST", "/v1/agents", spec)

    def update_agent(self, agent_id: str, spec: Dict[str, Any]) -> Dict[str, Any]:
        """Publish a new version. dev moves to it; prod does not."""
        return self.request("PUT", f"/v1/agents/{_q(agent_id)}", spec)

    def promote(self, agent_id: str, version: int, environment: str = "prod", note: str = "") -> Dict[str, Any]:
        return self.request("POST", f"/v1/agents/{_q(agent_id)}/promote", {"environment": environment, "version": version, "note": note})

    def list_models(self) -> Dict[str, Any]:
        return self.request("GET", "/v1/models")

    # -- runs ------------------------------------------------------------

    def create_run(self, agent_id: str, prompt: str, thread_id: Optional[str] = None,
                   end_user_id: Optional[str] = None, environment: Optional[str] = None,
                   account_id: Optional[str] = None) -> Dict[str, Any]:
        body: Dict[str, Any] = {"prompt": prompt}
        if thread_id:
            body["threadId"] = thread_id
        if end_user_id:
            body["endUserId"] = end_user_id
        if account_id is not None:
            body["accountId"] = _account(account_id)
        if environment:
            body["environment"] = environment
        return self.request("POST", f"/v1/agents/{_q(agent_id)}/runs", body)

    def get_run(self, run_id: str) -> Dict[str, Any]:
        return self.request("GET", f"/v1/runs/{_q(run_id)}")

    def list_runs(self, agent_id: Optional[str] = None, status: Optional[str] = None, limit: int = 100) -> List[Dict[str, Any]]:
        return _list(self.request("GET", "/v1/runs", query={"agentId": agent_id, "status": status, "limit": limit}), "runs")

    def run_events(self, run_id: str) -> List[Dict[str, Any]]:
        return _list(self.request("GET", f"/v1/runs/{_q(run_id)}/events"), "events")

    def wait_for_run(self, run_id: str, timeout: float = 600.0, poll: float = 1.0) -> Dict[str, Any]:
        """Poll until the run is no longer running, and return it."""
        deadline = time.monotonic() + timeout
        while True:
            run = self.get_run(run_id)
            if run.get("status") != "running":
                return run
            if time.monotonic() > deadline:
                raise TimeoutError(f"run {run_id} still running after {timeout}s")
            time.sleep(poll)

    def cancel_run(self, run_id: str) -> Dict[str, Any]:
        """Stop a run and return it.

        Its status is "cancelled" once it has stopped, and what the agent had written is in
        ``finalText``. A run that had already finished comes back as it ended. If yaaf is
        still stopping the run, its status is "running": wait_for_run() waits for the end.
        """
        return self.request("POST", f"/v1/runs/{_q(run_id)}/cancel")

    def send_run_message(self, run_id: str, content: str, message_id: str = "") -> Dict[str, Any]:
        """Tell an agent something while it works.

        Only runs of agents with ``runtime.longRunning`` take messages. Send a message again
        with the same ``message_id`` when you got no answer: the agent gets it once.
        """
        body = {"content": content}
        if message_id:
            body["messageId"] = message_id
        return self.request("POST", f"/v1/runs/{_q(run_id)}/messages", body)

    def resolve_approval(self, run_id: str, call_id: str, approved: bool, reason: str = "") -> Dict[str, Any]:
        return self.request("POST", f"/v1/runs/{_q(run_id)}/approvals/{_q(call_id)}", {"approved": approved, "reason": reason})

    # -- threads ---------------------------------------------------------

    def create_thread(self, agent_id: str, end_user_id: Optional[str] = None, account_id: Optional[str] = None) -> Dict[str, Any]:
        body: Dict[str, Any] = {"agentId": agent_id}
        if end_user_id:
            body["endUserId"] = end_user_id
        if account_id is not None:
            body["accountId"] = _account(account_id)
        return self.request("POST", "/v1/threads", body)

    def get_thread(self, thread_id: str) -> Dict[str, Any]:
        return self.request("GET", f"/v1/threads/{_q(thread_id)}")

    def send_message(self, thread_id: str, content: str, environment: Optional[str] = None) -> Dict[str, Any]:
        body: Dict[str, Any] = {"content": content}
        if environment:
            body["environment"] = environment
        return self.request("POST", f"/v1/threads/{_q(thread_id)}/messages", body)

    def thread_events(self, thread_id: str, after_seq: int = 0) -> List[Dict[str, Any]]:
        return _list(self.request("GET", f"/v1/threads/{_q(thread_id)}/events", query={"afterSeq": after_seq}), "events")

    @staticmethod
    def _open_stream(req: urllib.request.Request, timeout: Optional[float]) -> Any:
        try:
            return urllib.request.urlopen(req, timeout=timeout)
        except urllib.error.HTTPError as e:
            raise _http_error(e) from None

    def stream(self, thread_id: str, after_seq: int = 0, until_run: Optional[str] = None) -> Iterator[Dict[str, Any]]:
        """Yield events from the thread's SSE stream.

        With ``until_run``, stops after that run's run.completed, run.failed or run.cancelled.
        """
        url = f"{self.base_url}/v1/threads/{_q(thread_id)}/stream"
        if after_seq:
            url += f"?afterSeq={after_seq}"
        headers = self._headers()
        headers["Accept"] = "text/event-stream"
        req = urllib.request.Request(url, headers=headers)
        global _socket_timeout_supported
        read_timeout = self.stream_read_timeout
        if _socket_timeout_supported is False:
            read_timeout = _fallback_stream_timeout(self.stream_read_timeout)
            resp = self._open_stream(req, read_timeout)
        else:
            resp = self._open_stream(req, self.stream_connect_timeout)
            _socket_timeout_supported = _set_read_timeout(resp, self.stream_read_timeout)
            if not _socket_timeout_supported:
                # The short connect timeout would stay in force for reads and
                # trip between heartbeats: reopen with one timeout long
                # enough for both.
                resp.close()
                read_timeout = _fallback_stream_timeout(self.stream_read_timeout)
                resp = self._open_stream(req, read_timeout)
        with resp:
            data: List[str] = []
            lines = iter(resp)
            while True:
                try:
                    raw = next(lines)
                except StopIteration:
                    return
                except socket.timeout:  # an alias of TimeoutError on 3.10+
                    raise TimeoutError(
                        f"thread {thread_id} stream sent nothing for {read_timeout}s"
                    ) from None
                line = raw.decode("utf-8").rstrip("\r\n")
                if line.startswith("data:"):
                    data.append(line[5:].lstrip())
                    continue
                if line or not data:
                    continue
                try:
                    ev = json.loads("\n".join(data))
                finally:
                    data = []
                yield ev
                if until_run and ev.get("runId") == until_run and ev.get("type") in _RUN_ENDED:
                    return

    def chat(self, thread_id: str, content: str) -> str:
        """Send a message and return the assistant's final text."""
        events = self.thread_events(thread_id)
        last = max((e.get("seq") or 0 for e in events), default=0)
        run_id = self.send_message(thread_id, content)["runId"]
        for ev in self.stream(thread_id, after_seq=last, until_run=run_id):
            if ev.get("runId") != run_id:
                continue
            if ev.get("type") in _RUN_ENDED:
                break
        # Also covers a stream that closed early: wait for the run itself.
        run = self.wait_for_run(run_id)
        if run.get("status") == "failed":
            raise YaafError(500, run.get("error") or "run failed", run)
        return run.get("finalText") or ""

    # -- end users -------------------------------------------------------

    def mint_end_user_token(self, end_user_id: str, agent_ids: Optional[List[str]] = None, environment: str = "prod",
                            account_id: Optional[str] = None) -> Dict[str, Any]:
        """Mint a short-lived JWT for one of your users (call from your server).

        account_id is your own id for the customer the user belongs to, if you have such customers.
        """
        body: Dict[str, Any] = {"endUserId": end_user_id, "agentIds": agent_ids or [], "environment": environment}
        if account_id is not None:
            body["accountId"] = _account(account_id)
        return self.request("POST", "/v1/auth/end-user-token", body)

    def delete_end_user(self, end_user_id: str, account_id: Optional[str] = None) -> Dict[str, Any]:
        """Delete a user's conversations, files, memories and connected accounts."""
        return self.request("DELETE", f"/v1/users/{_q(end_user_id)}", query={"accountId": None if account_id is None else _account(account_id)})

    # -- customer accounts -----------------------------------------------

    def list_accounts(self, q: Optional[str] = None, limit: int = 100, offset: int = 0) -> List[Dict[str, Any]]:
        """Your customer accounts with this month's usage, those that spent most first."""
        return _list(self.request("GET", "/v1/accounts", query={"q": q, "limit": limit, "offset": offset}), "accounts")

    def get_account(self, account_id: str) -> Dict[str, Any]:
        return self.request("GET", f"/v1/accounts/{_q(account_id)}")

    def update_account(self, account_id: str, name: Optional[str] = None, limits: Optional[Dict[str, Any]] = None) -> Dict[str, Any]:
        """Set an account's name or limits, creating it if needed. limits replaces all of its own limits."""
        body: Dict[str, Any] = {}
        if name is not None:
            body["name"] = name
        if limits is not None:
            body["limits"] = limits
        return self.request("PUT", f"/v1/accounts/{_q(account_id)}", body)

    def delete_account(self, account_id: str) -> Dict[str, Any]:
        """Delete an account and the data of all its users."""
        return self.request("DELETE", f"/v1/accounts/{_q(account_id)}")

    # -- evals -----------------------------------------------------------

    def create_eval(self, agent_id: str, cases: List[Dict[str, Any]], targets: Optional[List[Dict[str, Any]]] = None, name: str = "") -> Dict[str, Any]:
        """Run a test set against targets (versions, environments, harnesses or models)."""
        body: Dict[str, Any] = {"agentId": agent_id, "cases": cases, "name": name}
        if targets:
            body["targets"] = targets
        return self.request("POST", "/v1/evals", body)

    def get_eval(self, eval_id: str) -> Dict[str, Any]:
        return self.request("GET", f"/v1/evals/{_q(eval_id)}")

    def wait_for_eval(self, eval_id: str, timeout: float = 1800.0, poll: float = 2.0) -> Dict[str, Any]:
        deadline = time.monotonic() + timeout
        while True:
            ev = self.get_eval(eval_id)
            if ev.get("status") != "running":
                return ev
            if time.monotonic() > deadline:
                raise TimeoutError(f"eval {eval_id} still running after {timeout}s")
            time.sleep(poll)

    # -- webhooks --------------------------------------------------------

    def list_webhooks(self) -> List[Dict[str, Any]]:
        return _list(self.request("GET", "/v1/webhooks"), "webhooks")

    def create_webhook(self, url: str, events: Optional[List[str]] = None, description: str = "") -> Dict[str, Any]:
        """Subscribe a URL. The returned ``secret`` is shown only once."""
        body: Dict[str, Any] = {"url": url, "description": description}
        if events:
            body["events"] = events
        return self.request("POST", "/v1/webhooks", body)

    def delete_webhook(self, webhook_id: str) -> None:
        self.request("DELETE", f"/v1/webhooks/{_q(webhook_id)}")

    def test_webhook(self, webhook_id: str) -> Dict[str, Any]:
        return self.request("POST", f"/v1/webhooks/{_q(webhook_id)}/test")


def verify_webhook_signature(raw_body: bytes, header: Optional[str], secret: str, tolerance: int = 300, now: Optional[float] = None) -> bool:
    """Check an X-Yaaf-Signature header against the raw request body.

    Returns False (never raises) for a missing or malformed header, and for an
    empty secret, which could otherwise be used to forge a signature.
    """
    if not header or not isinstance(header, str) or not secret:
        return False
    parts: Dict[str, str] = {}
    for p in header.split(","):
        k, sep, v = p.strip().partition("=")
        if sep:
            parts.setdefault(k.strip(), v.strip())
    try:
        ts = int(parts.get("t", ""))
    except ValueError:
        return False
    if abs((now if now is not None else time.time()) - ts) > tolerance:
        return False
    expected = hmac.new(secret.encode(), f"{ts}.".encode() + raw_body, hashlib.sha256).hexdigest().encode()
    try:
        got = parts.get("v1", "").encode("ascii")
    except UnicodeEncodeError:
        return False
    return hmac.compare_digest(expected, got)
