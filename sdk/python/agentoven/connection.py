"""
agentoven.connection: talk to agents the way an application talks to a database.

::

    from agentoven import connect, Approve

    with connect("https://agents.example.com", kitchen="finance", api_key=KEY) as conn:
        with conn.agent("billing").session() as s:
            run = s.send("Refund order 7")     # returns when the run finishes, or pauses for a person
            if run.paused:
                for a in run.approvals():
                    print(a.title, a.tool_calls)
                run.approve(comment="ok")
            print(run.output)

Streaming, the run's id, the two places a run can wait for a person and (where the server asks for one) the
electronic signature are handled here. Set ``on_approval`` to answer pauses as they happen, and ``on_sign`` to
capture a signature. Everything else the control plane does is on ``conn.client``, an
:class:`~agentoven.client.AgentOvenClient`.
"""

from __future__ import annotations

import contextlib
import json
import os
import queue
import socket
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
from dataclasses import dataclass, field
from typing import Any, Callable, Dict, Iterator, List, Mapping, Optional, Union

from agentoven.client import SIGNING_TOKEN_HEADER, AgentOvenAPIError, AgentOvenClient, _api_error, _OPENER
from agentoven.tasks import parse_sse

__all__ = [
    "connect",
    "Connection",
    "AgentRef",
    "Session",
    "Run",
    "RunStream",
    "StreamEvent",
    "Approval",
    "Approve",
    "Reject",
    "SignPrompt",
    "SignatureRequired",
    "StreamInterrupted",
]

#: Statuses after which a run does not move again.
FINISHED = ("completed", "failed", "cancelled", "stalled", "stopped")
_PAUSE_EVENTS = ("paused", "budget_paused", "stall_paused")
#: The server holds a hosted agent's tool call for up to about four minutes while a person decides, with the
#: call that ran the agent still open. A run's request therefore waits at least this long.
_RUN_TIMEOUT = 300.0
#: A handler that keeps approving a run that keeps pausing is stopped after this many decisions in one call.
_MAX_DECISIONS = 50
#: How long a stream is given to close by itself after it says the run ended. The control plane saves the
#: run's trace before it closes; a hosted agent's relayed stream may not close at all.
_CLOSE_GRACE = 2.0
#: A hosted agent process names its tool frames differently from the control plane's own loop.
_HOSTED_FRAMES = {"tool_call": "tool_call_start", "tool_result": "tool_call_end"}


# ── what a handler returns ────────────────────────────────────────────────────


@dataclass(frozen=True)
class Approve:
    """Let the run go on. ``comment`` is recorded (and, on a signed server, signed with the decision).
    ``extend`` is what a budget pause is raised by, for example ``{"add_cost_usd": 2.0}``."""

    comment: Optional[str] = None
    extend: Optional[Mapping[str, Any]] = None


@dataclass(frozen=True)
class Reject:
    """Refuse. For a tool call, ``reason`` is what the model is told."""

    reason: Optional[str] = None


Decision = Union[Approve, Reject, None]


@dataclass
class SignPrompt:
    """What ``on_sign`` is asked for. ``method`` is ``"password"`` (return the password of the signer's local
    account, or ``None`` to decline) or ``"device"`` (show ``verification_url`` and ``user_code`` to the
    person; they sign in their browser through the identity provider, and the return value is ignored).
    ``title`` and ``display`` are what the person is signing, as the server describes it."""

    method: str
    meaning: str
    title: str
    display: Mapping[str, Any]
    approval: "Approval"
    verification_url: str = ""
    user_code: str = ""
    expires_in: int = 0


class SignatureRequired(AgentOvenAPIError):
    """The server applies this decision only with a signature, and none could be captured: no ``on_sign`` is set,
    it declined, or this server cannot capture one from this account outside the dashboard."""

    @property
    def message(self) -> str:
        if isinstance(self.detail, Mapping):
            return str(self.detail.get("message") or self.detail.get("error"))
        return str(self.detail)


class StreamInterrupted(RuntimeError):
    """The event stream ended before the run said how it ended. ``run`` holds the run's id when the stream
    named it; ``run.refresh()`` says where it stands. A run is never reported finished on a guess."""

    def __init__(self, message: str, run: Optional["Run"] = None) -> None:
        super().__init__(message)
        self.run = run


# ── connect ───────────────────────────────────────────────────────────────────


def connect(
    url: Optional[str] = None,
    *,
    kitchen: Optional[str] = None,
    api_key: Optional[str] = None,
    token: Optional[str] = None,
    timeout: Optional[float] = None,
    on_approval: Optional[Callable[["Approval"], Decision]] = None,
    on_sign: Optional[Callable[[SignPrompt], Optional[str]]] = None,
    sign_in_browser: bool = False,
    poll_interval: float = 1.0,
) -> "Connection":
    """Open a connection to a control plane.

    ``url`` may carry the kitchen as a query parameter (``https://host?kitchen=finance``). It may not carry a
    credential: URLs end up in logs. Pass ``api_key`` (a service's key) or ``token`` (a signed-in person's
    token). What is left out is read from ``AGENTOVEN_URL``, ``AGENTOVEN_KITCHEN`` and ``AGENTOVEN_API_KEY``.

    ``sign_in_browser=True`` has every signature made on the server's own page, whatever kind of account it
    is, so this program never handles a password: ``on_sign`` is only asked to show the link and code. An
    account that uses single sign-on always signs that way.

    Only a person can sign a decision. A connection made with a machine credential can run agents and see what
    is waiting, and on a server that requires signatures it cannot decide.
    """
    url = url or os.environ.get("AGENTOVEN_URL") or "http://localhost:8080"
    parts = urllib.parse.urlsplit(url)
    if parts.scheme not in ("http", "https") or not parts.netloc:
        raise ValueError(f"the server URL must start with http:// or https://, not {url!r}")
    if "@" in parts.netloc:
        raise ValueError("put the credential in api_key= or token=, not in the URL")
    query = dict(urllib.parse.parse_qsl(parts.query, keep_blank_values=True))
    unknown = sorted(set(query) - {"kitchen"})
    if unknown:
        raise ValueError(f"a connection URL takes only ?kitchen=, not {', '.join(unknown)}: credentials go in api_key= or token=")
    if kitchen and query.get("kitchen") and query["kitchen"] != kitchen:
        raise ValueError("the URL and kitchen= name different kitchens")
    if api_key and token:
        raise ValueError("pass api_key= or token=, not both")
    base = urllib.parse.urlunsplit((parts.scheme, parts.netloc, parts.path.rstrip("/"), "", ""))
    client = AgentOvenClient(
        url=base,
        api_key=token or api_key or os.environ.get("AGENTOVEN_API_KEY"),
        kitchen=kitchen or query.get("kitchen") or os.environ.get("AGENTOVEN_KITCHEN") or "default",
        timeout=timeout,
    )
    return Connection(client, on_approval=on_approval, on_sign=on_sign, sign_in_browser=sign_in_browser, poll_interval=poll_interval)


class Connection:
    """A connection to one kitchen of one control plane. Use :func:`connect`."""

    def __init__(
        self,
        client: AgentOvenClient,
        *,
        on_approval: Optional[Callable[["Approval"], Decision]] = None,
        on_sign: Optional[Callable[[SignPrompt], Optional[str]]] = None,
        sign_in_browser: bool = False,
        poll_interval: float = 1.0,
    ) -> None:
        if poll_interval <= 0:
            raise ValueError("poll_interval must be a positive number of seconds")
        self.client = client
        self.on_approval = on_approval
        self.on_sign = on_sign
        self.sign_in_browser = sign_in_browser
        self.poll_interval = poll_interval
        self._closed = False

    def __enter__(self) -> "Connection":
        self._check_open()
        return self

    def __exit__(self, *exc: Any) -> None:
        self.close()

    def close(self) -> None:
        """Stop using the connection. Requests are one HTTP exchange each, so nothing is held open; a closed
        connection refuses further calls, which catches a use after the ``with`` block."""
        self._closed = True

    def _check_open(self) -> None:
        if self._closed:
            raise RuntimeError("this connection is closed")

    def _request(
        self, method: str, path: str, body: Optional[dict] = None, headers: Optional[dict] = None, timeout: Optional[float] = None
    ) -> Any:
        self._check_open()
        return self.client._request(method, path, body, headers, timeout=timeout)

    def _run_timeout(self) -> float:
        return max(self.client._timeout, _RUN_TIMEOUT)

    def agent(self, name: str) -> "AgentRef":
        """The agent called ``name``. Nothing is sent until you run it."""
        if not name:
            raise ValueError("an agent needs a name")
        return AgentRef(self, name)

    def run(self, run_id: str) -> "Run":
        """A run started earlier, by its id (an agent run or a recipe run): where it stands now."""
        run = Run(self, run_id)
        run.refresh()
        return run

    # ── approvals ────────────────────────────────────────────────────────────

    def approvals(
        self,
        *,
        run: Optional[str] = None,
        session: Optional[str] = None,
        agent: Optional[str] = None,
        gate: Optional[str] = None,
        limit: Optional[int] = None,
    ) -> List["Approval"]:
        """What is waiting for a person, oldest first, across agent runs and recipe gates. ``run`` and
        ``session`` take ids. A recipe run has no session, so ``session=`` matches agent runs only."""
        query = {k: v for k, v in (("run_id", run), ("session_id", session), ("agent", agent), ("gate", gate), ("limit", limit)) if v}
        path = "/api/v1/approvals/pending" + (f"?{urllib.parse.urlencode(query)}" if query else "")
        reply = self._request("GET", path)
        return [Approval(self, item) for item in reply.get("approvals") or []]

    def wait_for_approvals(
        self, *, run: Optional[str] = None, session: Optional[str] = None, agent: Optional[str] = None, timeout: Optional[float] = None
    ) -> List["Approval"]:
        """Block until something matching is waiting for a person, and return it. Returns an empty list after
        ``timeout`` seconds."""
        deadline = None if timeout is None else time.monotonic() + timeout
        while True:
            found = self.approvals(run=run, session=session, agent=agent)
            if found or (deadline is not None and time.monotonic() >= deadline):
                return found
            time.sleep(self.poll_interval)

    def watch_approvals(
        self, *, run: Optional[str] = None, session: Optional[str] = None, agent: Optional[str] = None, timeout: Optional[float] = None
    ) -> Iterator["Approval"]:
        """Yield each approval once as it appears, until ``timeout`` seconds have passed (for ever when it is
        ``None``: stop by leaving the loop)."""
        seen: set = set()
        deadline = None if timeout is None else time.monotonic() + timeout
        while True:
            current = self.approvals(run=run, session=session, agent=agent)
            for approval in current:
                if approval._key not in seen:
                    yield approval
            seen = {a._key for a in current}
            if deadline is not None and time.monotonic() >= deadline:
                return
            time.sleep(self.poll_interval)

    # ── deciding ─────────────────────────────────────────────────────────────

    def _decide(self, approval: "Approval", approved: bool, comment: Optional[str], extend: Optional[Mapping[str, Any]]) -> "Run":
        if extend is not None and (not approved or approval.gate != "budget_extension"):
            raise ValueError("extend= goes with approving a budget pause")
        decide = approval.raw.get("decide") or {}
        path, note_field = decide.get("path"), decide.get("note_field") or "note"
        if not path or not path.startswith("/api/v1/"):
            raise ValueError("the server did not say how this approval is decided")
        body: Dict[str, Any] = {"approved": approved}
        if comment:
            body[note_field] = comment
        if extend is not None:
            body["extend"] = dict(extend)
        # What is signed is what the decision carries. A recipe gate's signature covers the gate, not the
        # comment; a paused run's covers its note and its budget extension.
        payload: Dict[str, Any] = {}
        if approval.gate != "recipe_gate":
            payload = {k: body[k] for k in ("note", "extend") if k in body}
        headers: Dict[str, str] = {}
        if approval.signature_required:
            headers[SIGNING_TOKEN_HEADER] = self._sign(approval, approved, payload)
        try:
            reply = self._request("POST", path, body, headers)
        except AgentOvenAPIError as exc:
            paused = _paused_reply(exc)
            if paused is not None:
                reply = paused
            elif not headers and _error_code(exc) == "signature_required":
                headers[SIGNING_TOKEN_HEADER] = self._sign(approval, approved, payload)
                try:
                    reply = self._request("POST", path, body, headers)
                except AgentOvenAPIError as again:
                    paused = _paused_reply(again)
                    if paused is None:
                        raise
                    reply = paused
            else:
                raise
        run = Run(self, approval.run_id, agent=approval.agent, session_id=approval.session_id, kind=approval.kind)
        if isinstance(reply, Mapping) and reply.get("status") == "completed" and "response" in reply:
            run._finish_from_reply(reply)
            return run
        run.refresh()
        # The server may not have moved the run on yet. What was just decided is not waiting any more.
        run.pending = [a for a in run.pending if a._key != approval._key]
        return run

    def _sign(self, approval: "Approval", approved: bool, payload: Mapping[str, Any]) -> str:
        meaning = "approved" if approved else "rejected"
        if self.on_sign is None:
            raise SignatureRequired(403, {"error": "signature_required", "message":
                "this server applies the decision only with a signature: set on_sign on the connection"})
        challenge = self.client.signature_challenge(approval.gate, approval.record_id, meaning, payload)
        subject = challenge.get("subject") or {}
        prompt = SignPrompt(method="password", meaning=meaning, title=str(subject.get("title") or approval.title),
                            display=subject.get("display") or {}, approval=approval)
        if challenge.get("reauth") == "password" and not self.sign_in_browser:
            password = self.on_sign(prompt)
            if not password:
                raise SignatureRequired(403, {"error": "signature_declined", "message": "on_sign gave no password, so nothing was signed or decided"})
            reply = self.client.request_signing_token(approval.gate, approval.record_id, meaning, subject["digest"], password, payload)
            return reply["signing_token"]
        return self._sign_on_device(approval, meaning, payload, prompt)

    def _sign_on_device(self, approval: "Approval", meaning: str, payload: Mapping[str, Any], prompt: SignPrompt) -> str:
        """The person signs in their browser, through their identity provider; this waits for the token."""
        try:
            start = self._request("POST", "/api/v1/signatures/device",
                                  {"gate": approval.gate, "record_id": approval.record_id, "meaning": meaning, "payload": dict(payload)})
        except AgentOvenAPIError as exc:
            if exc.status_code in (404, 405):
                raise SignatureRequired(exc.status_code, {"error": "device_signing_unavailable", "message":
                    "this account signs through its identity provider and this server cannot capture that outside the dashboard: sign there"}) from exc
            raise
        prompt.method = "device"
        prompt.verification_url = str(start.get("verification_url_complete") or start.get("verification_url") or "")
        prompt.user_code = str(start.get("user_code") or "")
        prompt.expires_in = int(start.get("expires_in") or 0)
        self.on_sign(prompt)  # type: ignore[misc]
        interval = max(float(start.get("interval") or 2), 0.0) or self.poll_interval
        deadline = time.monotonic() + (prompt.expires_in or 600)
        while time.monotonic() < deadline:
            time.sleep(interval)
            try:
                reply = self._request("POST", "/api/v1/signatures/device/token", {"device_code": start["device_code"]})
            except AgentOvenAPIError as exc:
                code = _error_code(exc)
                if code == "authorization_pending":
                    continue
                if code == "slow_down":
                    interval += 2
                    continue
                raise SignatureRequired(exc.status_code, exc.detail) from exc
            return reply["signing_token"]
        raise SignatureRequired(403, {"error": "expired_token", "message": "nobody signed before the request expired"})


# ── agents and sessions ───────────────────────────────────────────────────────


class AgentRef:
    """One agent of the connection's kitchen."""

    def __init__(self, conn: Connection, name: str) -> None:
        self.connection = conn
        self.name = name

    def __repr__(self) -> str:
        return f"AgentRef({self.name!r})"

    def run(
        self,
        message: str,
        *,
        session_id: Optional[str] = None,
        variables: Optional[Mapping[str, str]] = None,
        thinking: bool = False,
        wait: Optional[float] = None,
    ) -> "Run":
        """Run the agent and return when it finishes or pauses for a person.

        With ``on_approval`` set on the connection, pauses are put to it and the run carries on. ``wait`` blocks
        up to that many seconds for somebody else (in the dashboard or in chat) to decide a pause that is left.
        """
        run = self._invoke(self._body(message, session_id, variables, thinking))
        if run._flight is None:
            run = self._answer(run)
        if wait is not None and run.paused:
            run.wait(timeout=wait)
        return run

    def stream(
        self, message: str, *, session_id: Optional[str] = None, variables: Optional[Mapping[str, str]] = None, thinking: bool = False
    ) -> "RunStream":
        """Run the agent and iterate over what happens. ``stream.run`` holds the result once the loop ends."""
        return RunStream(self, self._body(message, session_id, variables, thinking))

    def session(self, session_id: Optional[str] = None, *, max_turns: Optional[int] = None) -> "Session":
        """A conversation with the agent. With no ``session_id`` a new one is made when it is first used; with
        one, that conversation is continued."""
        return Session(self, session_id, max_turns)

    def pending(self) -> List["Approval"]:
        """What this agent's runs are waiting for."""
        return self.connection.approvals(agent=self.name)

    def _path(self, suffix: str) -> str:
        return f"/api/v1/agents/{urllib.parse.quote(self.name, safe='')}{suffix}"

    def _body(self, message: str, session_id: Optional[str], variables: Optional[Mapping[str, str]], thinking: bool) -> Dict[str, Any]:
        if not message:
            raise ValueError("a run needs a message")
        body: Dict[str, Any] = {"message": message}
        if session_id:
            body["session_id"] = session_id
        if variables:
            body["variables"] = dict(variables)
        if thinking:
            body["thinking_enabled"] = True
        return body

    def _invoke(self, body: Dict[str, Any]) -> "Run":
        # A hosted agent's tool call waits for a person while the request that ran the agent is still open,
        # so a pause has to be looked for alongside it. The conversation id is how its approval is told
        # apart from everybody else's: a run without one gets its own.
        body.setdefault("session_id", "run-" + uuid.uuid4().hex)
        return _Flight(self, body).drive()

    def _invoke_once(self, body: Dict[str, Any]) -> "Run":
        try:
            reply = self.connection._request("POST", self._path("/invoke"), body, timeout=self.connection._run_timeout())
        except AgentOvenAPIError as exc:
            reply = _paused_reply(exc)
            if reply is None:
                raise
        run = Run(self.connection, str(reply.get("trace_id") or ""), agent=self.name,
                  session_id=str(reply.get("session_id") or body.get("session_id") or ""))
        if reply.get("status") == "paused":
            run.status = "paused"
            run.raw = dict(reply)
            run.pending = self.connection.approvals(run=run.id)
        else:
            run._finish_from_reply(reply)
        return run

    def _answer(self, run: "Run") -> "Run":
        """Put what a paused run waits for to ``on_approval``, until it ends, or the handler leaves one."""
        handler = self.connection.on_approval
        decisions = 0
        while handler is not None and run.paused and run.pending and decisions < _MAX_DECISIONS:
            approval = run.pending[0]
            decision = handler(approval)
            if decision is None:
                break
            run._after_decision(approval._apply(decision))
            decisions += 1
        return run


class _Flight:
    """A run's request while it is open. It either returns (the run finished, or paused in a way the server
    reports in the reply), or a hosted agent's tool call is held for a person while it stays open. In the
    second case the caller gets a paused run that keeps hold of the request: once someone decides, the same
    request returns with the answer."""

    def __init__(self, agent: AgentRef, body: Dict[str, Any]) -> None:
        self.agent = agent
        self.session_id = str(body["session_id"])
        self.handled: set = set()
        self._result: Optional["Run"] = None
        self._error: Optional[BaseException] = None
        self._worker = threading.Thread(target=self._call, args=(body,), daemon=True)
        self._worker.start()

    def _call(self, body: Dict[str, Any]) -> None:
        try:
            self._result = self.agent._invoke_once(body)
        except BaseException as exc:  # handed to the caller's thread
            self._error = exc

    @property
    def done(self) -> bool:
        return not self._worker.is_alive()

    def result(self) -> "Run":
        if self._error is not None:
            raise self._error
        assert self._result is not None
        return self._result

    def held(self) -> List["Approval"]:
        """The tool calls of this request that are waiting and have not been handled."""
        try:
            waiting = self.agent.connection.approvals(session=self.session_id)
        except AgentOvenAPIError:
            return []  # looking is best effort; the request itself still says how the run ends
        if self.done:
            return []  # a pause the request itself reports is answered from its reply, once
        return [a for a in waiting if a._key not in self.handled]

    def drive(self, deadline: Optional[float] = None) -> "Run":
        """Wait until the request returns, or something is left waiting for somebody else."""
        conn = self.agent.connection
        while True:
            wait = conn.poll_interval
            if deadline is not None:
                wait = max(0.0, min(wait, deadline - time.monotonic()))
            self._worker.join(wait)
            if self.done:
                return self.result()
            for approval in self.held():
                self.handled.add(approval._key)
                decision = conn.on_approval(approval) if conn.on_approval is not None else None
                if decision is None:
                    run = Run(conn, approval.run_id, agent=self.agent.name, session_id=self.session_id, status="paused")
                    run.pending, run._flight = [approval], self
                    return run
                approval._apply(decision)
            if deadline is not None and time.monotonic() >= deadline:
                raise TimeoutError(f"the run of {self.agent.name} is still waiting")


class Session:
    """A conversation with one agent: every message is sent with what came before. Leaving the ``with`` block
    keeps the conversation on the server; :meth:`delete` removes it."""

    def __init__(self, agent: AgentRef, session_id: Optional[str], max_turns: Optional[int]) -> None:
        if session_id and max_turns is not None:
            raise ValueError("max_turns is set when a session is made, not when one is continued")
        self.agent = agent
        self._id = session_id
        self._max_turns = max_turns

    def __enter__(self) -> "Session":
        self.open()
        return self

    def __exit__(self, *exc: Any) -> None:
        return None

    def open(self) -> "Session":
        """Make the session on the server, if it is a new one."""
        if self._id is None:
            body = {} if self._max_turns is None else {"max_turns": self._max_turns}
            self._id = self.agent.connection._request("POST", self.agent._path("/sessions"), body)["id"]
        return self

    @property
    def id(self) -> str:
        self.open()
        assert self._id is not None
        return self._id

    def send(self, message: str, *, variables: Optional[Mapping[str, str]] = None, thinking: bool = False, wait: Optional[float] = None) -> "Run":
        """Send a message and return when the run finishes or pauses for a person (see :meth:`AgentRef.run`).
        It runs the agent with its tools, so a session's run can pause for approval."""
        return self.agent.run(message, session_id=self.id, variables=variables, thinking=thinking, wait=wait)

    def stream(self, message: str, *, variables: Optional[Mapping[str, str]] = None, thinking: bool = False) -> "RunStream":
        return self.agent.stream(message, session_id=self.id, variables=variables, thinking=thinking)

    def approvals(self) -> List["Approval"]:
        """What this conversation's runs are waiting for."""
        return self.agent.connection.approvals(session=self.id)

    def history(self) -> Dict[str, Any]:
        """The session as the server keeps it: messages, turns, tokens and cost."""
        return self.agent.connection._request("GET", self.agent._path(f"/sessions/{urllib.parse.quote(self.id, safe='')}"))

    def delete(self) -> None:
        self.agent.connection._request("DELETE", self.agent._path(f"/sessions/{urllib.parse.quote(self.id, safe='')}"))


# ── runs and approvals ────────────────────────────────────────────────────────


@dataclass
class Run:
    """One run of an agent or a recipe, as last seen."""

    connection: Connection = field(repr=False)
    id: str = ""
    agent: str = ""
    session_id: str = ""
    kind: str = "agent"
    status: str = "running"
    #: The answer of a completed run: text for an agent, the output object for a recipe.
    output: Any = None
    error: str = ""
    usage: Mapping[str, Any] = field(default_factory=dict)
    content_withheld: bool = False
    result_blocked: bool = False
    pending: List["Approval"] = field(default_factory=list)
    raw: Mapping[str, Any] = field(default_factory=dict, repr=False)
    _flight: Optional["_Flight"] = field(default=None, repr=False, compare=False)

    @property
    def paused(self) -> bool:
        return self.status == "paused"

    @property
    def completed(self) -> bool:
        return self.status == "completed"

    @property
    def finished(self) -> bool:
        return self.status in FINISHED

    def _finish_from_reply(self, reply: Mapping[str, Any]) -> None:
        self.status, self.pending, self.raw = "completed", [], dict(reply)
        self.output = reply.get("response")
        self.usage = reply.get("usage") or {}
        self.session_id = str(reply.get("session_id") or self.session_id or "")
        self.id = str(reply.get("trace_id") or self.id)

    def refresh(self) -> "Run":
        """Ask the server where the run stands."""
        if self._flight is not None:
            if self._flight.done:
                self._land(self._flight.result())
            else:
                waiting = self.connection.approvals(session=self.session_id)
                self.pending, self.status = waiting, "paused" if waiting else "running"
            return self
        if not self.id:
            raise ValueError("this run has no id")
        view = self.connection._request("GET", f"/api/v1/runs/{urllib.parse.quote(self.id, safe='')}")
        self.raw = view
        self.status = str(view.get("status") or self.status)
        self.kind = str(view.get("kind") or self.kind)
        self.agent = str(view.get("agent") or self.agent or "")
        self.session_id = str(view.get("session_id") or self.session_id or "")
        self.output = view.get("result")
        self.error = str(view.get("error") or "")
        self.content_withheld = bool(view.get("content_withheld"))
        self.result_blocked = bool(view.get("result_blocked"))
        self.pending = [Approval(self.connection, item) for item in view.get("pending") or []]
        return self

    def _absorb(self, other: "Run") -> None:
        """Take on what a decision returned: this stays the run the caller holds."""
        for name in ("status", "output", "error", "usage", "content_withheld", "result_blocked", "pending", "raw"):
            setattr(self, name, getattr(other, name))
        self.session_id = other.session_id or self.session_id
        self.agent = other.agent or self.agent

    def _land(self, result: "Run") -> None:
        """The open request returned: this run is what it returned."""
        self._flight = None
        self.id = result.id or self.id
        self._absorb(result)

    def _after_decision(self, outcome: "Run") -> None:
        flight = self._flight
        if flight is None:
            self._absorb(outcome)
            return
        # The decision released the call the open request is waiting on: follow the request to the end,
        # or to the next thing it waits for.
        result = flight.drive()
        if result._flight is None:
            self._land(result)
            self.connection.agent(self.agent)._answer(self)
        else:
            self.id, self.status, self.pending = result.id, result.status, result.pending

    def approvals(self) -> List["Approval"]:
        """What this run is waiting for now (a recipe run's includes its sub-recipes')."""
        if self._flight is not None:
            self.pending = self.connection.approvals(session=self.session_id)
            return list(self.pending)
        self.pending = self.connection.approvals(run=self.id)
        return list(self.pending)

    def _only_approval(self) -> "Approval":
        waiting = self.pending or self.approvals()
        if len(waiting) != 1:
            raise ValueError(f"run {self.id} is waiting for {len(waiting)} approvals: "
                             + ("nothing to decide" if not waiting else "pick one from run.approvals() and decide it"))
        return waiting[0]

    def approve(self, comment: Optional[str] = None, *, extend: Optional[Mapping[str, Any]] = None) -> "Run":
        """Approve the one thing this run is waiting for."""
        self._after_decision(self._only_approval().approve(comment, extend=extend))
        return self

    def reject(self, reason: Optional[str] = None) -> "Run":
        """Refuse the one thing this run is waiting for."""
        self._after_decision(self._only_approval().reject(reason))
        return self

    def wait(self, timeout: Optional[float] = None) -> "Run":
        """Block until the run finishes, or pauses on something that was not waiting when this was called. It is
        how a run decided elsewhere is collected. Raises :class:`TimeoutError` after ``timeout`` seconds."""
        before = {a._key for a in self.pending}
        deadline = None if timeout is None else time.monotonic() + timeout
        if self._flight is not None:
            result = self._flight.drive(deadline)
            if result._flight is None:
                self._land(result)
            else:
                self.id, self.status, self.pending = result.id, result.status, result.pending
            return self
        while True:
            self.refresh()
            if self.finished or self.status == "interrupted":
                return self
            if self.paused and any(a._key not in before for a in self.pending):
                return self
            if deadline is not None and time.monotonic() >= deadline:
                raise TimeoutError(f"run {self.id} is still {self.status} after {timeout}s")
            time.sleep(self.connection.poll_interval)


class Approval:
    """One thing waiting for a person. ``gate`` is ``tool_approval``, ``budget_extension``,
    ``resume_guidance`` or ``recipe_gate``."""

    def __init__(self, conn: Connection, raw: Mapping[str, Any]) -> None:
        self.connection = conn
        self.raw: Mapping[str, Any] = raw
        self.id: str = str(raw.get("id") or "")
        self.record_id: str = str(raw.get("record_id") or self.id)
        self.gate: str = str(raw.get("gate") or "")
        self.kind: str = str(raw.get("kind") or "agent")
        self.run_id: str = str(raw.get("run_id") or "")
        self.session_id: str = str(raw.get("session_id") or "")
        self.agent: str = str(raw.get("agent") or "")
        self.recipe: str = str(raw.get("recipe") or "")
        self.step: str = str(raw.get("step") or "")
        self.title: str = str(raw.get("title") or self.gate)
        self.requested_at: str = str(raw.get("requested_at") or "")
        self.requested_by: str = str(raw.get("requested_by") or "")
        #: What is being asked. Empty when this reader may not see content (``content_withheld``).
        self.details: Mapping[str, Any] = raw.get("details") or {}
        self.content_withheld: bool = bool(raw.get("content_withheld"))
        self.signature_required: bool = bool(raw.get("signature_required"))

    def __repr__(self) -> str:
        return f"Approval(id={self.id!r}, gate={self.gate!r}, title={self.title!r})"

    @property
    def _key(self) -> tuple:
        # The same run can pause again at the same gate on a later turn: the turn tells them apart.
        turn = self.details.get("turn")
        calls = tuple(str(c.get("id")) for c in self.tool_calls)
        return (self.gate, self.record_id, turn, calls)

    @property
    def tool_calls(self) -> List[Mapping[str, Any]]:
        """The calls a tool approval is about: each has ``name`` and ``arguments``."""
        return list(self.details.get("tool_calls") or [])

    def approve(self, comment: Optional[str] = None, *, extend: Optional[Mapping[str, Any]] = None) -> Run:
        """Approve it. Returns the run as it stands afterwards: finished, paused again, or still going."""
        return self.connection._decide(self, True, comment, extend)

    def reject(self, reason: Optional[str] = None) -> Run:
        """Refuse it. Returns the run as it stands afterwards."""
        return self.connection._decide(self, False, reason, None)

    def _apply(self, decision: Decision) -> Run:
        if isinstance(decision, Approve):
            return self.approve(decision.comment, extend=decision.extend)
        if isinstance(decision, Reject):
            return self.reject(decision.reason)
        # Nothing else decides. A handler that returns True or a string by accident must not approve a call.
        raise TypeError(f"on_approval returns Approve(...), Reject(...) or None, not {type(decision).__name__}")


# ── streaming ─────────────────────────────────────────────────────────────────


@dataclass
class StreamEvent:
    """One thing that happened. ``type`` is ``turn_start``, ``token``, ``thinking_token``, ``tool_call_start``,
    ``tool_call_end``, ``turn_end``, ``approval_needed`` (see ``approvals``), ``done`` (``content`` is the final
    answer), ``error``, or a budget or context notice."""

    type: str
    content: str = ""
    tool_call: Optional[Mapping[str, Any]] = None
    tool_result: Optional[Mapping[str, Any]] = None
    approvals: List[Approval] = field(default_factory=list)
    raw: Mapping[str, Any] = field(default_factory=dict)


class RunStream:
    """The events of one run. Iterate once; ``run`` is filled in as the run reports itself.

    A pause arrives as an ``approval_needed`` event, and with ``on_approval`` set it is put to the handler there.
    A run the control plane executes ends its stream at a pause: the continuation of a decided run is not
    streamed, it arrives as the ``done`` event. A hosted agent's stream stays open while its tool call waits,
    and carries on once somebody decides."""

    def __init__(self, agent: AgentRef, body: Dict[str, Any]) -> None:
        self._agent = agent
        self._body = body
        self._used = False
        body.setdefault("session_id", "run-" + uuid.uuid4().hex)
        self.run = Run(agent.connection, "", agent=agent.name, session_id=str(body["session_id"]))

    def __iter__(self) -> Iterator[StreamEvent]:
        if self._used:
            raise RuntimeError("a stream is read once")
        self._used = True
        conn = self._agent.connection
        conn._check_open()
        client = conn.client
        headers = {**client._headers(), "Accept": "text/event-stream"}
        req = urllib.request.Request(client._url + self._agent._path("/invoke/stream"), data=json.dumps(self._body).encode(),
                                     headers=headers, method="POST")
        try:
            resp = _OPENER.open(req, timeout=conn._run_timeout())
        except urllib.error.HTTPError as exc:
            raw = exc.read()
            try:
                detail: Any = json.loads(raw)
            except ValueError:
                detail = raw.decode(errors="replace")
            error = _api_error(exc.code, detail, {k.lower(): v for k, v in exc.headers.items()})
            paused = _paused_reply(error)
            if paused is None:
                raise error from exc
            yield from self._paused(paused)
            return
        with resp, _hung_up(resp):
            if "text/event-stream" not in (resp.headers.get("Content-Type") or ""):
                # A pause found before anything was sent is answered as one JSON reply.
                reply = json.loads(resp.read() or b"{}")
                if reply.get("status") != "paused":
                    raise StreamInterrupted("the server answered without a stream", self.run)
                yield from self._paused(reply)
                return
            pause: Optional[Mapping[str, Any]] = None
            held: set = set()
            tokens: List[str] = []
            ended_at: Optional[float] = None
            for frame in _frames_or_quiet(resp, min(conn.poll_interval, _CLOSE_GRACE)):
                if ended_at is not None and time.monotonic() - ended_at >= _CLOSE_GRACE:
                    break
                if frame is None:
                    if ended_at is None:
                        yield from self._held_while_open(held)
                    continue
                if ended_at is not None:
                    continue
                try:
                    data = json.loads(frame["data"])
                except ValueError:
                    continue
                if not isinstance(data, Mapping):
                    continue
                kind = str(data.get("type") or frame.get("event") or "")
                tool_call, tool_result = data.get("tool_call"), data.get("tool_result")
                if kind == "tool_call":
                    tool_call = {"name": data.get("name"), "arguments": data.get("args")}
                elif kind == "tool_result":
                    tool_result = {"name": data.get("name"), "content": data.get("result")}
                kind = _HOSTED_FRAMES.get(kind, kind)
                self._note_ids(data.get("trace"))
                if kind in _PAUSE_EVENTS:
                    pause = data
                    continue
                content = str(data.get("content") or data.get("err") or data.get("error") or "")
                if kind == "turn_start":
                    tokens = []
                elif kind == "token":
                    tokens.append(content)
                elif kind == "done":
                    # A hosted agent's done frame carries no answer: it is what the tokens said.
                    content = content or "".join(tokens)
                    self.run.status, self.run.output = "completed", content
                    self.run.usage = (data.get("trace") or {}).get("usage") or data.get("usage") or {}
                    ended_at = time.monotonic()
                elif kind == "error":
                    self.run.status, self.run.error = "failed", content
                    ended_at = time.monotonic()
                yield StreamEvent(type=kind, content=content, tool_call=tool_call, tool_result=tool_result, raw=data)
        if pause is not None:
            yield from self._paused(pause)
        elif self.run.status not in ("completed", "failed"):
            raise StreamInterrupted("the stream ended before the run said how it ended", self.run)

    def _held_while_open(self, held: set) -> Iterator[StreamEvent]:
        """The stream is quiet: a hosted agent's tool call may be waiting for a person behind it."""
        conn = self._agent.connection
        try:
            waiting = conn.approvals(session=str(self._body["session_id"]))
        except AgentOvenAPIError:
            return
        fresh = [a for a in waiting if a._key not in held]
        if not fresh:
            return
        held.update(a._key for a in fresh)
        # A run the control plane executes says it paused on the stream itself; only a held call is
        # reported from here, so that one pause is not announced twice.
        fresh = [a for a in fresh if a.run_id != self.run.id]
        if not fresh:
            return
        yield StreamEvent(type="approval_needed", approvals=fresh)
        if conn.on_approval is not None:
            for approval in fresh:
                decision = conn.on_approval(approval)
                if decision is not None:
                    approval._apply(decision)

    def _note_ids(self, trace: Any) -> None:
        if isinstance(trace, Mapping):
            self.run.id = str(trace.get("trace_id") or self.run.id)
            self.run.session_id = str(trace.get("session_id") or self.run.session_id)

    def _paused(self, info: Mapping[str, Any]) -> Iterator[StreamEvent]:
        run = self.run
        run.id = str(info.get("trace_id") or run.id)
        run.session_id = str(info.get("session_id") or run.session_id)
        run.status, run.raw = "paused", dict(info)
        if not run.id:
            raise StreamInterrupted("the run paused and the server did not say which run it is: use session.approvals()", run)
        run.pending = run.connection.approvals(run=run.id)
        yield StreamEvent(type="approval_needed", approvals=list(run.pending), raw=info)
        self._agent._answer(run)
        if run.completed:
            yield StreamEvent(type="done", content=str(run.output or ""), raw=run.raw)


@contextlib.contextmanager
def _hung_up(resp: Any) -> Iterator[None]:
    """Shut the connection down before the response is closed. A stream is read on a second thread, and
    closing a response waits for a read that is in progress, which on a stream the server leaves open is for
    ever: a hosted agent's relayed stream need not close after it says the run ended, and a caller may leave
    the loop early. Shutting the socket down makes that read return."""
    try:
        yield
    finally:
        try:
            resp.fp.raw._sock.shutdown(socket.SHUT_RDWR)
        except (AttributeError, OSError):
            pass  # already finished and closed


def _frames_or_quiet(resp: Any, quiet_after: float) -> Iterator[Optional[Dict[str, Any]]]:
    """The response's server-sent events, and ``None`` each time ``quiet_after`` seconds pass without one."""
    frames: "queue.Queue" = queue.Queue()

    def read() -> None:
        try:
            for frame in parse_sse(raw.decode("utf-8", errors="replace") for raw in resp):
                frames.put(("frame", frame))
            frames.put(("end", None))
        except BaseException as exc:  # handed to the reader of the stream
            frames.put(("error", exc))

    threading.Thread(target=read, daemon=True).start()
    while True:
        try:
            kind, value = frames.get(timeout=quiet_after)
        except queue.Empty:
            yield None
            continue
        if kind == "end":
            return
        if kind == "error":
            raise value
        yield value


def _error_code(exc: AgentOvenAPIError) -> str:
    detail = exc.detail
    if isinstance(detail, Mapping):
        code = detail.get("error")
        if isinstance(code, Mapping):
            code = code.get("code")
        return str(code or detail.get("code") or "")
    return ""


def _paused_reply(exc: AgentOvenAPIError) -> Optional[Dict[str, Any]]:
    """A run that paused at its budget or for repeating itself is answered with 402 or 409. It is a pause, not
    a failure: return the reply, or None for anything else."""
    detail = exc.detail
    if exc.status_code in (402, 409) and isinstance(detail, Mapping) and detail.get("status") == "paused" and detail.get("trace_id"):
        return dict(detail)
    return None
