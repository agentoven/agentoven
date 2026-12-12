"""CrewAI: replay (ADR-0064 part 7.2).

The entry is a Crew, or a function returning one. Its agents use the run's model (`agentoven_runtime.model()`, a
CrewAI LLM) and tools (`agentoven_runtime.tools()`, CrewAI tools). CrewAI has no step control, so each step runs
the crew again from the start: the model's earlier answers and the tools' earlier results come from the run's
record, until the crew reaches new ground. A tool call that needs a person raises PauseRequested, which derives
from BaseException so CrewAI cannot catch it and call the model again as if the call had happened; the worker
exits and the next step replays.

Prompts must repeat exactly: use `agentoven_runtime.now()` for dates (CrewAI's own inject_date puts the wall clock
in the prompt). The deploy-time replay check finds code that does not.
"""

import os
from typing import Any, Optional

import agentoven_runtime as ao

os.environ.setdefault("CREWAI_DISABLE_TELEMETRY", "true")
os.environ.setdefault("OTEL_SDK_DISABLED", "true")


def _llm_class():
    from crewai import BaseLLM

    class AgentOvenCrewLLM(BaseLLM):
        """The run's model for CrewAI: each call is recorded in the run and answered from the record on replay."""

        def call(self, messages, tools=None, callbacks=None, available_functions=None, from_task=None,
                 from_agent=None, response_model=None):
            if isinstance(messages, str):
                messages = [{"role": "user", "content": messages}]
            plain = [{"role": m.get("role", "user"), "content": m.get("content", "")} for m in messages]
            params = {}
            if self.stop:
                params["stop"] = list(self.stop)[:4]
            reply = ao.call_model(plain, None, **params)
            return reply.get("content") or ""

        def supports_function_calling(self):
            return False

        def get_context_window_size(self):
            return 128000

    return AgentOvenCrewLLM


def crew_llm(**params):
    cls = _llm_class()
    return cls(model=os.environ.get("AGENTOVEN_MODEL_NAME", "agentoven"), **params)


def _tool_class():
    from crewai.tools import BaseTool

    class AgentOvenCrewTool(BaseTool):
        """A tool run by the control plane: approvals, guardrails and the audit apply, and it runs at most once."""

        def _run(self, **kwargs: Any) -> str:
            return ao.call_tool(self.name, {k: v for k, v in kwargs.items() if v is not None})

    return AgentOvenCrewTool


def crew_tools():
    from pydantic import create_model

    cls = _tool_class()
    out = []
    for spec in ao.tool_specs():
        props = (spec.schema or {}).get("properties") or {}
        required = set((spec.schema or {}).get("required") or [])
        fields = {name: (Any, ... if name in required else None) for name in props}
        args_model = create_model(f"{spec.name}_args", **fields)
        out.append(cls(name=spec.name, description=spec.description or spec.name, args_schema=args_model))
    return out


def run(entry, job):
    crew = entry() if callable(entry) and not hasattr(entry, "kickoff") else entry
    if not hasattr(crew, "kickoff"):
        raise RuntimeError("the entry must be a CrewAI Crew, or a function that returns one")
    result = crew.kickoff(inputs={"input": job.get("input", "")})
    return getattr(result, "raw", None) or str(result)
