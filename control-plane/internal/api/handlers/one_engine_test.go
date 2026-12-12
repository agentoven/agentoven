package handlers_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentoven/agentoven/control-plane/internal/process"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// ADR-0064 Phase 1: one engine for native agents. A native agent (no framework runtime, no entrypoint of its
// own) is run by the control plane's loop on every route, even when a process from an older version is still
// recorded for it. Before, /agents/{name}/a2a and /invoke sent it to agent_runner.py whenever its process was
// up, so the same agent ran on two engines depending on the route.

func nativeWithStaleProcess(t *testing.T) (*mmEnv, *fakeProcess) {
	t.Helper()
	e := newMMEnv(t, "openai", "gpt-4o")
	pod := newFakeProcess(t, "answer from the old runner")
	ag, _ := e.s.GetAgent(context.Background(), "default", "ag")
	ag.Process = &models.ProcessInfo{Status: models.ProcessRunning, Endpoint: pod.srv.URL}
	ag.BackendEndpoint = pod.srv.URL
	if err := e.s.UpdateAgent(context.Background(), ag); err != nil {
		t.Fatal(err)
	}
	return e, pod
}

func TestANativeAgentRunsOnTheLoopOverA2A(t *testing.T) {
	e, pod := nativeWithStaleProcess(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"tasks/send","params":{"message":{"role":"user","parts":[{"type":"text","text":"hello"}]},"metadata":{"agent_name":"someone-else"}}}`
	req := withChiParam(withKitchen(httptest.NewRequest(http.MethodPost, "/agents/ag/a2a", strings.NewReader(body)), "default"), "agentName", "ag")
	rec := httptest.NewRecorder()
	e.h.A2AAgentEndpoint(rec, req)
	var out map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["error"] != nil {
		t.Fatalf("A2A to a native agent: %v", out)
	}
	if pod.calls() != 0 {
		t.Fatal("a native agent was proxied to a process; the control plane's loop must run it")
	}
	if !strings.Contains(e.prov.all(), "hello") {
		t.Fatalf("the loop must have called the model with the message: %s", e.prov.all())
	}
}

func TestANativeAgentRunsOnTheLoopOverInvoke(t *testing.T) {
	e, pod := nativeWithStaleProcess(t)
	rec := call(e.h.InvokeAgent, "/api/v1/agents/ag/invoke", `{"message":"hi there"}`, map[string]string{"agentName": "ag"})
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if pod.calls() != 0 {
		t.Fatal("invoke proxied a native agent to a process")
	}
}

func TestWhichAgentsRunTheirOwnCode(t *testing.T) {
	e, _ := nativeWithStaleProcess(t)
	ag, _ := e.s.GetAgent(context.Background(), "default", "ag")
	if ag.RunsOwnCode() || !ag.RunsOnControlPlaneLoop() {
		t.Fatal("a native agent with a stale process is a loop agent")
	}
	ag.Runtime = models.RuntimeLangGraph
	if !ag.RunsOwnCode() || ag.RunsOnControlPlaneLoop() {
		t.Fatal("a framework agent runs its own code")
	}
	ag.Runtime, ag.Entrypoint = "", "python agent.py"
	if !ag.RunsOwnCode() {
		t.Fatal("a native agent with its own entrypoint runs its own code")
	}
}

func TestNothingIsStartedForANativeAgent(t *testing.T) {
	m := process.NewManager()
	_, err := m.Start(context.Background(), &models.Agent{Name: "n", Kitchen: "k", Mode: models.AgentModeManaged})
	if !errors.Is(err, process.ErrRunsOnLoop) {
		t.Fatalf("starting a process for a native agent: want ErrRunsOnLoop, got %v", err)
	}
}

func TestOlderA2AMethodsAreRefusedByNameOnTheLoop(t *testing.T) {
	e, pod := nativeWithStaleProcess(t)
	body := `{"jsonrpc":"2.0","id":4,"method":"message/stream","params":{"message":{"role":"user","parts":[{"type":"text","text":"x"}]}}}`
	req := withChiParam(withKitchen(httptest.NewRequest(http.MethodPost, "/agents/ag/a2a", strings.NewReader(body)), "default"), "agentName", "ag")
	rec := httptest.NewRecorder()
	e.h.A2AAgentEndpoint(rec, req)
	if !strings.Contains(rec.Body.String(), "-32601") || pod.calls() != 0 {
		t.Fatalf("want -32601 and no proxy: %s", rec.Body.String())
	}
}
