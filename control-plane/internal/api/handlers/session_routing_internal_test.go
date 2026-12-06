package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/agentoven/agentoven/control-plane/internal/sessions"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// A native agent's process keeps no conversation, so a call that names a stored session must not be sent to
// it; a hosted framework keeps its own memory and must still get the call.
func TestOnlyANativeAgentsStoredSessionStaysOnTheControlPlane(t *testing.T) {
	h := &Handlers{Sessions: sessions.NewMemorySessionStore()}
	if err := h.Sessions.CreateSession(context.Background(), &models.Session{ID: "s1", AgentName: "bot", Kitchen: "default"}); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	for _, c := range []struct {
		runtime models.AgentRuntime
		session string
		want    bool
	}{
		{"", "s1", true},
		{models.RuntimeAgentOven, "s1", true},
		{models.RuntimeAgentOven, "", false},
		{models.RuntimeAgentOven, "a-thread-id-of-the-callers", false},
		{models.RuntimeLangGraph, "s1", false},
		{models.RuntimeDeepAgents, "s1", false},
		{models.RuntimeCustom, "s1", false},
	} {
		if got := h.keepsOwnTranscript(r, &models.Agent{Name: "bot", Runtime: c.runtime}, c.session); got != c.want {
			t.Errorf("runtime %q session %q = %v, want %v", c.runtime, c.session, got, c.want)
		}
	}
}
