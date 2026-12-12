"""A Pro-only call against a community server says so and how to reach us, instead of a bare 404."""

import pytest

from agentoven import AgentOvenAPIError, AgentOvenClient, ProFeatureRequired


def client(api):
    return AgentOvenClient(url=api.url, kitchen="default")


def test_a_route_the_community_server_lacks_names_pro_and_the_contact(api):
    api.reply_raw("GET", "/api/v1/scenarios", "404 page not found\n", status=404)
    api.reply("GET", "/api/v1/info", {"edition": "community"})
    with pytest.raises(ProFeatureRequired) as e:
        client(api)._get("/api/v1/scenarios")
    msg = str(e.value)
    assert "GET /api/v1/scenarios is an AgentOven Pro feature" in msg
    assert "agentoven@techdwarfs.com" in msg
    assert e.value.status_code == 404  # code that already handles a 404 keeps working
    assert isinstance(e.value, AgentOvenAPIError)


def test_a_pro_server_route_miss_stays_a_plain_404(api):
    api.reply_raw("GET", "/api/v1/zz", "404 page not found\n", status=404)
    api.reply("GET", "/api/v1/info", {"edition": "enterprise"})
    with pytest.raises(AgentOvenAPIError) as e:
        client(api)._get("/api/v1/zz")
    assert not isinstance(e.value, ProFeatureRequired)


def test_a_missing_entity_is_not_a_pro_feature(api):
    api.reply("GET", "/api/v1/agents/nope", {"error": "agent not found: nope"}, status=404)
    with pytest.raises(AgentOvenAPIError) as e:
        client(api)._get("/api/v1/agents/nope")
    assert not isinstance(e.value, ProFeatureRequired)
    assert not any(r["path"] == "/api/v1/info" for r in api.requests)  # no extra call on an ordinary 404
