"""LangGraph, LangChain `create_agent` and Deep Agents: step-driven (ADR-0064 part 7.2).

The entry is a compiled graph, a StateGraph, or a function returning either. The graph runs with a checkpointer
whose contents are kept in the run (state "langgraph"), not in the worker: a pause is LangGraph's own interrupt (a
tool call that needs a person raises it), the worker saves the checkpoint and exits, and the next step loads it and
resumes the graph with the decision. Calls the graph already made are answered from the run's record, and a tool
call is never run twice. A graph must tolerate a resumed node running again from its start.
"""

import base64
import pickle
from collections import defaultdict

import agentoven_runtime as ao

STATE = "langgraph"


def _plain(value):
    """defaultdicts made by the saver hold lambdas, which do not pickle: keep their data only."""
    if isinstance(value, defaultdict) or isinstance(value, dict):
        return {k: _plain(v) for k, v in value.items()}
    return value


def _snapshot(saver):
    data = {name: _plain(getattr(saver, name)) for name in ("storage", "writes", "blobs") if hasattr(saver, name)}
    return {"format": "inmemory-pickle-1", "data": base64.b64encode(pickle.dumps(data)).decode()}


def _restore(saver, snap):
    if not snap or snap.get("format") != "inmemory-pickle-1":
        return
    data = pickle.loads(base64.b64decode(snap["data"]))
    for name, value in data.items():
        target = getattr(saver, name, None)
        if target is None:
            continue
        if name == "storage":
            for thread, namespaces in value.items():
                for ns, checkpoints in namespaces.items():
                    target[thread][ns].update(checkpoints)
        else:
            target.update(value)


def _graph(entry, saver):
    from langgraph.graph import StateGraph

    obj = entry() if callable(entry) and not hasattr(entry, "invoke") and not isinstance(entry, StateGraph) else entry
    if isinstance(obj, StateGraph):
        return obj.compile(checkpointer=saver)
    if hasattr(obj, "checkpointer"):
        obj.checkpointer = saver
        return obj
    raise RuntimeError("the entry must be a LangGraph graph (compiled or not), or a function that returns one")


def _answer(result):
    messages = result.get("messages") if isinstance(result, dict) else None
    if messages:
        last = messages[-1]
        content = getattr(last, "content", last)
        if isinstance(content, list):  # content blocks
            return "".join(b.get("text", "") if isinstance(b, dict) else str(b) for b in content)
        return str(content)
    return result if isinstance(result, str) else str(result)


def run(entry, job):
    from langgraph.checkpoint.memory import InMemorySaver
    from langgraph.types import Command

    saver = InMemorySaver()
    _restore(saver, ao.load_state(STATE))
    graph = _graph(entry, saver)
    config = {"configurable": {"thread_id": ao.run_id()}, "recursion_limit": 100}
    if job.get("resume") is not None:
        inp = Command(resume=job["resume"])
    else:
        inp = {"messages": [{"role": "user", "content": job.get("input", "")}]}
    try:
        result = graph.invoke(inp, config)
    finally:
        ao.save_state(STATE, _snapshot(saver))  # the checkpoint goes to the run whatever happens
    if isinstance(result, dict) and result.get("__interrupt__"):
        raise ao.PauseRequested("graph", "interrupted: waiting for a person")
    return _answer(result)
