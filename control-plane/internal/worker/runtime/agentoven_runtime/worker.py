"""`python -m agentoven_runtime.worker`: run one step of a run and report its outcome (ADR-0064 part 7.1).

The control plane starts this with the run's settings in the environment and the step's job in
AGENTOVEN_JOB_FILE: {"input": text, "resume": {"approved": bool, "note": text} or null}. The step ends with one
outcome: completed (with the answer), paused (a tool call needs a person; the place is saved), or failed.
"""

import asyncio
import importlib
import inspect
import json
import os
import sys
import traceback

from . import PauseRequested
from ._client import Client, Heartbeat


def load_entry(entry):
    """Import "module:attribute" from the code's folder."""
    if ":" not in entry:
        raise RuntimeError(f"the entry {entry!r} must be module:attribute, for example agent:graph")
    module_name, attr = entry.split(":", 1)
    code_dir = os.environ.get("AGENTOVEN_CODE_DIR", "")
    if code_dir and code_dir not in sys.path:
        sys.path.insert(0, code_dir)
    module = importlib.import_module(module_name)
    obj = module
    for part in attr.split("."):
        obj = getattr(obj, part)
    return obj


def adapter_for(framework):
    framework = (framework or "custom").lower()
    if framework in ("langgraph", "langchain", "deepagents"):
        from .adapters import langgraph as a
        return a
    if framework == "crewai":
        from .adapters import crewai as a
        return a
    from .adapters import custom as a
    return a


def maybe_await(value):
    if inspect.isawaitable(value):
        return asyncio.run(value)
    return value


def main():
    with open(os.environ["AGENTOVEN_JOB_FILE"]) as f:
        job = json.load(f)
    os.environ.setdefault("AGENTOVEN_INPUT", job.get("input", ""))
    if (os.environ.get("AGENTOVEN_FRAMEWORK") or "").lower() == "crewai":
        # CrewAI sends telemetry unless told not to; set before the agent's code imports it.
        os.environ.setdefault("CREWAI_DISABLE_TELEMETRY", "true")
        os.environ.setdefault("OTEL_SDK_DISABLED", "true")
    client = Client()
    beat = Heartbeat(client)
    beat.start()
    try:
        entry = load_entry(os.environ["AGENTOVEN_ENTRY"])
        adapter = adapter_for(os.environ.get("AGENTOVEN_FRAMEWORK"))
        output = adapter.run(entry, job)
        if not isinstance(output, str):
            output = json.dumps(output) if output is not None else ""
        client.outcome("completed", output=output)
    except PauseRequested as p:
        client.outcome("paused", error=str(p))
    except SystemExit:
        raise
    except BaseException:  # noqa: BLE001 — any failure of the agent's code is the step's outcome
        client.outcome("failed", error=traceback.format_exc(limit=8)[-4000:])
    finally:
        beat.stop()


if __name__ == "__main__":
    main()
