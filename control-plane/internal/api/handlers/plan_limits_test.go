package handlers_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/agentoven/agentoven/control-plane/internal/router"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// The community edition enforces its plan limits (10 agents, 2 model providers) across the installation; an
// edition that reports itself otherwise is not limited here.
func TestTheCommunityPlanLimitsAreEnforced(t *testing.T) {
	h, s := newTestHandlers(t)
	h.Router = router.NewModelRouter(s)
	info := models.CommunityServerInfo("test")
	info.Limits = &models.PlanLimits{MaxAgents: 2, MaxProviders: 1}
	h.ServerInfo = info
	for i, want := range []int{http.StatusCreated, http.StatusCreated, http.StatusForbidden} {
		rec := call(h.RegisterAgent, "/api/v1/agents", `{"name":"a`+string(rune('0'+i))+`","description":"x"}`, nil)
		if rec.Code != want {
			t.Fatalf("agent %d: want %d, got %d %s", i, want, rec.Code, rec.Body)
		}
		if want == http.StatusForbidden && !strings.Contains(rec.Body.String(), "agentoven@techdwarfs.com") {
			t.Fatalf("the refusal says how to get more: %s", rec.Body)
		}
	}
	for i, want := range []int{http.StatusCreated, http.StatusForbidden} {
		rec := call(h.CreateProvider, "/api/v1/models/providers", `{"name":"p`+string(rune('0'+i))+`","kind":"ollama","endpoint":"http://127.0.0.1:11434","models":["m"]}`, nil)
		if rec.Code != want {
			t.Fatalf("provider %d: want %d, got %d %s", i, want, rec.Code, rec.Body)
		}
	}
	h.ServerInfo.Edition = "enterprise"
	if rec := call(h.RegisterAgent, "/api/v1/agents", `{"name":"a9","description":"x"}`, nil); rec.Code != http.StatusCreated {
		t.Fatalf("another edition is not limited here: %d", rec.Code)
	}
}
