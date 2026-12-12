"""LangChain objects for the run's model and tools (ADR-0064 part 7.4).

`chat_model()` is a LangChain chat model whose every call goes through agentoven_runtime.call_model, so it is
recorded in the run and answered from the record when the same request comes again. `langchain_tools()` are
LangChain tools whose every call goes through the control plane's broker; a call that needs a person stops the
graph with LangGraph's interrupt, and the next step resumes it.

A call's place in the run is derived from what identifies it: the model's tool_call_id for a tool call (it is in
the checkpointed message, so it is the same when LangGraph re-runs a tool node after a resume), the request itself
for a model call.
"""

import contextvars
import hashlib
import json

from langchain_core.language_models.chat_models import BaseChatModel
from langchain_core.messages import AIMessage, convert_to_openai_messages
from langchain_core.outputs import ChatGeneration, ChatResult
from langchain_core.tools import StructuredTool
from langchain_core.utils.function_calling import convert_to_openai_tool

import agentoven_runtime as ao

_tool_call_id = contextvars.ContextVar("agentoven_tool_call_id", default="")


def stable_position(*parts):
    """A position for an effect that has no place in a sequence: stable for the same identity."""
    h = hashlib.sha256("\x00".join(str(p) for p in parts).encode()).hexdigest()
    return int(h[:7], 16)  # 28 bits: positive and far from the ordinal positions replay uses


class AgentOvenChatModel(BaseChatModel):
    """The run's model. Tools bound with bind_tools are sent as OpenAI tools."""

    params: dict = {}

    @property
    def _llm_type(self):
        return "agentoven"

    def bind_tools(self, tools, **kwargs):
        return self.bind(tools=[convert_to_openai_tool(t) for t in tools], **kwargs)

    def _generate(self, messages, stop=None, run_manager=None, **kwargs):
        body_messages = convert_to_openai_messages(messages)
        tools = kwargs.pop("tools", None)
        params = dict(self.params)
        params.update({k: v for k, v in kwargs.items() if k in ("temperature", "max_tokens", "tool_choice", "top_p")})
        if stop:
            params["stop"] = stop
        pos = stable_position("model", json.dumps([body_messages, tools, params], sort_keys=True, default=str))
        reply = ao.call_model(body_messages, tools, position=pos, **params)
        tool_calls = []
        for tc in reply.get("tool_calls") or []:
            fn = tc.get("function") or {}
            try:
                args = json.loads(fn.get("arguments") or "{}")
            except ValueError:
                args = {}
            tool_calls.append({"name": fn.get("name", ""), "args": args, "id": tc.get("id", ""), "type": "tool_call"})
        msg = AIMessage(content=reply.get("content") or "", tool_calls=tool_calls)
        return ChatResult(generations=[ChatGeneration(message=msg)])


def chat_model(**params):
    return AgentOvenChatModel(params=params)


class AgentOvenTool(StructuredTool):
    """A tool run by the control plane. It remembers the model's tool_call_id for the call in progress."""

    def invoke(self, input, config=None, **kwargs):
        token = _tool_call_id.set(input.get("id", "") if isinstance(input, dict) and input.get("type") == "tool_call" else "")
        try:
            return super().invoke(input, config, **kwargs)
        finally:
            _tool_call_id.reset(token)

    async def ainvoke(self, input, config=None, **kwargs):
        token = _tool_call_id.set(input.get("id", "") if isinstance(input, dict) and input.get("type") == "tool_call" else "")
        try:
            return await super().ainvoke(input, config, **kwargs)
        finally:
            _tool_call_id.reset(token)


def _runner(name):
    def run(**arguments):
        call_id = _tool_call_id.get()
        pos = stable_position("tool", call_id) if call_id else stable_position("tool", name, json.dumps(arguments, sort_keys=True))
        try:
            return ao.call_tool(name, arguments, position=pos)
        except ao.PauseRequested:
            # Stop the graph here; LangGraph checkpoints it. When the next step resumes it, this call is made again
            # with the same position, and the control plane applies the person's decision to it.
            from langgraph.types import interrupt
            interrupt({"tool": name, "reason": "waiting for a person's approval"})
            return ao.call_tool(name, arguments, position=pos)
    return run


def langchain_tools():
    out = []
    for spec in ao.tool_specs():
        schema = dict(spec.schema or {"type": "object", "properties": {}})
        schema.setdefault("type", "object")
        schema.setdefault("properties", {})
        out.append(AgentOvenTool.from_function(func=_runner(spec.name), name=spec.name,
                                               description=spec.description or spec.name, args_schema=schema))
    return out
