"""Custom code: replay (ADR-0064 part 7.2).

The entry is a function taking the input text and returning the answer. Each step runs it again from the start;
every model call and tool call it already made is answered from the run's record, so it reaches new ground
without repeating an effect. Code must ask the same things in the same order: put the date in a prompt with
agentoven_runtime.now(), never the wall clock. If it asks something different, the record does not answer and
the call is made for real; a tool call is still never run twice, because the control plane keys it by position.
"""

from ..worker import maybe_await


def run(entry, job):
    return maybe_await(entry(job.get("input", "")))
