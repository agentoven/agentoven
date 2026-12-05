"""What the native client sends when it registers an agent, against a loopback server that records each request.

The control plane takes an ingredient as ``id``, ``name``, ``kind``, ``config`` and ``required`` (it refuses
``provider`` and ``role`` at the top level with 422 "there is no such field"), allows one model ingredient, and has
no ``system_prompt`` field. The README's examples write ``Ingredient.model(..., provider=..., role="fallback")`` and
``system_prompt=``; these tests pin that what goes out is what the server accepts.
"""

from __future__ import annotations

import json
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

import pytest

from agentoven import Agent, AgentOvenClient, Ingredient
from agentoven.agents import agent_to_wire, take_fallback_model


class _Recorder(BaseHTTPRequestHandler):
    seen: list = []

    def _reply(self, status: int, body: dict) -> None:
        data = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("content-type", "application/json")
        self.send_header("content-length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):  # noqa: N802 - the lookup register does first: no such agent yet
        self.seen.append(("GET", self.path, None))
        self._reply(404, {"error": "not found"})

    def do_POST(self):  # noqa: N802
        body = json.loads(self.rfile.read(int(self.headers.get("content-length", 0))) or b"{}")
        self.seen.append(("POST", self.path, body))
        self._reply(201, {"id": "a1", **body})

    def log_message(self, *args):  # quiet
        pass


@pytest.fixture
def server():
    _Recorder.seen = []
    httpd = HTTPServer(("127.0.0.1", 0), _Recorder)
    threading.Thread(target=httpd.serve_forever, daemon=True).start()
    yield f"http://127.0.0.1:{httpd.server_address[1]}", _Recorder.seen
    httpd.shutdown()


def _posted(seen):
    return [b for (m, p, b) in seen if m == "POST" and p == "/api/v1/agents"][-1]


def test_the_readme_agent_with_a_fallback_model_is_sent_as_the_server_takes_it(server):
    url, seen = server
    agent = Agent("summarizer", description="Summarizes documents with citations", ingredients=[
        Ingredient.model("gpt-4o", provider="my-openai"),
        Ingredient.model("claude-sonnet", provider="anthropic", role="fallback"),
        Ingredient.tool("document-reader", protocol="mcp"),
        Ingredient.prompt("system", text="You are a document summarizer."),
    ])
    AgentOvenClient(url=url).register(agent)
    body = _posted(seen)

    for ing in body["ingredients"]:
        assert set(ing) <= {"id", "name", "kind", "config", "required"}, ing
    assert [i["kind"] for i in body["ingredients"]] == ["model", "tool", "prompt"]  # one model ingredient
    assert body["ingredients"][0]["config"] == {"provider": "my-openai", "model": "gpt-4o"}
    assert body["ingredients"][1]["config"] == {"protocol": "mcp"}
    assert (body["backup_provider"], body["backup_model"]) == ("anthropic", "claude-sonnet")
    # validate=True judges the same body
    assert agent_to_wire(agent)["ingredients"] == body["ingredients"]


def test_provider_and_role_go_into_config_and_the_config_wins(server):
    url, seen = server
    agent = Agent("one", model_provider="anthropic", model_name="claude-haiku-4-5", system_prompt="Be brief.", ingredients=[
        Ingredient.model("claude-haiku-4-5", provider="anthropic", role="primary"),
        Ingredient.data("kb", provider="pinecone", config={"provider": "weaviate", "uri": "kb://docs"}),
    ])
    AgentOvenClient(url=url).register(agent)
    body = _posted(seen)

    assert "system_prompt" not in body
    model, data, prompt = body["ingredients"]
    assert model["config"] == {"provider": "anthropic", "role": "primary", "model": "claude-haiku-4-5"}
    assert data["config"] == {"provider": "weaviate", "uri": "kb://docs"}
    assert prompt == {"name": "system-prompt", "kind": "prompt", "config": {"text": "Be brief."}, "required": True}
    assert "backup_provider" not in body


def test_a_fallback_is_taken_only_beside_another_model_and_with_its_provider():
    alone = [{"kind": "model", "name": "m", "config": {"provider": "p", "role": "fallback"}}]
    assert take_fallback_model(alone) is None and len(alone) == 1
    no_provider = [{"kind": "model", "name": "a", "config": {"provider": "p"}},
                   {"kind": "model", "name": "b", "config": {"role": "fallback"}}]
    assert take_fallback_model(no_provider) is None and len(no_provider) == 2
    two = [{"kind": "model", "name": "a", "config": {"provider": "p"}},
           {"kind": "model", "name": "alias", "config": {"provider": "q", "model": "real", "role": "backup"}}]
    assert take_fallback_model(two) == ("q", "real") and [i["name"] for i in two] == ["a"]
