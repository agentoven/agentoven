"""The AgentOven runtime inside a worker (ADR-0064 part 7).

Agent code attaches what the control plane configured with one explicit line, for example::

    import agentoven_runtime as ao
    llm = ao.model()            # the run's model (a LangChain chat model when LangChain is installed)
    tools = ao.tools()          # the run's tools, called through the control plane

The control plane drives the run. Every model call and tool call has a place in the run; its outcome is recorded
before the code sees it, so a step that runs again is answered from the record and nothing runs twice. A tool
call that needs a person pauses the run: the worker saves its place and exits, and a later step continues it.
Standard library only; framework helpers import their framework when they are used.
"""

import json
import os
import time
import urllib.error
import urllib.request

from ._client import Client, ControlPlaneError

__all__ = ["model", "tools", "tool_specs", "call_model", "call_tool", "save_state", "load_state", "now", "run_id",
           "PauseRequested", "ToolSpec", "variables", "input_text"]


class PauseRequested(BaseException):
    """Raised when a tool call needs a person. It derives from BaseException, not Exception, so code (or a
    framework) that catches Exception cannot swallow it and carry on as if the call had run."""

    def __init__(self, tool, reason="waiting for a person's approval"):
        super().__init__(f"{tool}: {reason}")
        self.tool = tool
        self.reason = reason


class ToolSpec:
    """A tool the run may use: its name, description and JSON schema, and a way to call it."""

    def __init__(self, name, description, schema):
        self.name, self.description, self.schema = name, description, schema or {"type": "object", "properties": {}}

    def __call__(self, **arguments):
        return call_tool(self.name, arguments)

    def __repr__(self):
        return f"ToolSpec({self.name!r})"


class _Run:
    """The state of this step: the client, and the next position in the run."""

    def __init__(self):
        self.client = Client()
        self.position = 0
        self.started_at = os.environ.get("AGENTOVEN_RUN_STARTED_AT", "")

    def next_position(self):
        p = self.position
        self.position += 1
        return p


_run = None


def _current():
    global _run
    if _run is None:
        _run = _Run()
    return _run


def run_id():
    return os.environ.get("AGENTOVEN_RUN_ID", "")


def input_text():
    """The message the run was started with."""
    return os.environ.get("AGENTOVEN_INPUT", "")


def variables():
    """The variables the code declared, as the control plane gave them (also plain environment variables)."""
    names = [n for n in os.environ.get("AGENTOVEN_VARIABLES", "").split(",") if n]
    return {n: os.environ.get(n, "") for n in names}


def now():
    """The run's clock: the moment the run started, the same in every step, so a prompt that includes the date
    repeats exactly when the run is replayed (ADR-0064 part 7.2)."""
    raw = _current().started_at
    if raw:
        return raw
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())


# ── state ─────────────────────────────────────────────────

def save_state(name, value):
    _current().client.put_state(name, value)


def load_state(name, default=None):
    v = _current().client.get_state(name)
    return default if v is None else v


# ── tools ─────────────────────────────────────────────────

def tool_specs():
    """The run's tools as plain specs (name, description, schema), callable as ToolSpec(**arguments)."""
    raw = os.environ.get("AGENTOVEN_TOOLS_JSON", "")
    specs = json.loads(raw) if raw else []
    return [ToolSpec(t.get("name"), t.get("description", ""), t.get("schema")) for t in specs]


def tools():
    """The run's tools. Each is called through the control plane, which applies approvals, guardrails and the audit,
    and runs each call at most once. For LangGraph, LangChain and Deep Agents code they are LangChain tools;
    otherwise plain callables (ToolSpec)."""
    framework = os.environ.get("AGENTOVEN_FRAMEWORK", "").lower()
    if framework in ("langgraph", "langchain", "deepagents"):
        from .adapters.langchain_model import langchain_tools
        return langchain_tools()
    if framework == "crewai":
        from .adapters.crewai import crew_tools
        return crew_tools()
    return tool_specs()


def call_tool(name, arguments=None, position=None):
    """Call one tool through the control plane and return its text result. A call that needs a person raises
    PauseRequested; the worker then saves its place and exits."""
    run = _current()
    pos = run.next_position() if position is None else position
    out = run.client.call_tool(pos, name, arguments or {})
    err = out.get("error") or {}
    if err.get("kind") == "approval_pending":
        raise PauseRequested(name)
    if err and err.get("kind") not in (None, "approval_denied", "outcome_unknown"):
        # refused before it ran (unknown tool, guardrail, scope): the code sees the refusal as the result
        return "Error: " + (err.get("message") or err.get("kind"))
    return out.get("content", "")


# ── model ─────────────────────────────────────────────────

def _model_config():
    base = os.environ.get("AGENTOVEN_MODEL_BASE_URL", "").rstrip("/")
    if not base:
        raise RuntimeError("the control plane gave this run no model (AGENTOVEN_MODEL_BASE_URL is unset)")
    return base, os.environ.get("AGENTOVEN_MODEL_API_KEY", ""), os.environ.get("AGENTOVEN_MODEL_NAME", "")


def call_model(messages, tools=None, position=None, **params):
    """One chat-completion call to the run's model (OpenAI-compatible). It is recorded in the run: when the step
    runs again, the recorded answer is returned and the model is not called twice. Returns the reply message."""
    run = _current()
    base, key, model_name = _model_config()
    body = {"model": model_name, "messages": messages}
    if tools:
        body["tools"] = tools
    body.update(params)
    pos = run.next_position() if position is None else position
    recorded = run.client.find_effect(pos, body)
    if recorded and recorded.get("status") == "ok":
        return recorded.get("response") or {}
    req = urllib.request.Request(base + "/chat/completions", data=json.dumps(body).encode(), method="POST",
                                 headers={"Content-Type": "application/json", "Authorization": "Bearer " + key})
    try:
        with urllib.request.urlopen(req, timeout=float(os.environ.get("AGENTOVEN_MODEL_TIMEOUT", "300"))) as resp:
            reply = json.loads(resp.read())
    except urllib.error.HTTPError as e:
        detail = e.read().decode(errors="replace")[:300]
        run.client.record_effect(pos, "model_call", model_name, body, "error", {"status": e.code, "error": detail})
        raise RuntimeError(f"the model answered {e.code}: {detail}") from None
    message = ((reply.get("choices") or [{}])[0]).get("message") or {}
    usage = reply.get("usage") or {}
    u = {"input_tokens": usage.get("prompt_tokens", 0), "output_tokens": usage.get("completion_tokens", 0),
         "total_tokens": usage.get("total_tokens", 0)}
    stored = run.client.record_effect(pos, "model_call", model_name, body, "ok", message, u)
    eff = (stored or {}).get("effect") or {}
    return eff.get("response") or message  # if another step recorded first, its answer is the run's


def model(**params):
    """The run's model, ready for the framework the code uses: a LangChain chat model for LangGraph, LangChain and
    Deep Agents code, else a plain callable taking OpenAI-style messages and returning the reply message."""
    framework = os.environ.get("AGENTOVEN_FRAMEWORK", "").lower()
    if framework in ("langgraph", "langchain", "deepagents"):
        from .adapters.langchain_model import chat_model
        return chat_model(**params)
    if framework == "crewai":
        from .adapters.crewai import crew_llm
        return crew_llm(**params)
    return lambda messages, tools=None: call_model(messages, tools, **params)


__all__ += ["ControlPlaneError"]
