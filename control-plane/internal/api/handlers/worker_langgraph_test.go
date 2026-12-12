package handlers_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/agentoven/agentoven/control-plane/internal/executor"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// ADR-0064 Phase 3's test (part 14): a LangGraph agent pauses, the worker is gone, a later approval resumes it,
// and no tool ran twice. It needs a Python with LangGraph: AGENTOVEN_TEST_LANGGRAPH_PYTHON.

const langgraphAgent = `
import agentoven_runtime as ao
from langgraph.prebuilt import create_react_agent

graph = create_react_agent(ao.model(), ao.tools())
`

func TestALangGraphAgentPausesAndResumesWithoutRepeatingATool(t *testing.T) {
	python := os.Getenv("AGENTOVEN_TEST_LANGGRAPH_PYTHON")
	if python == "" {
		t.Skip("set AGENTOVEN_TEST_LANGGRAPH_PYTHON to a Python with langgraph and langchain-core")
	}
	w := newWorkerRig(t, langgraphAgent)
	w.runs.Python = python
	// The model: the first call asks for the tool, the call after the tool's result answers.
	var calls int32
	model := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		atomic.AddInt32(&calls, 1)
		var body struct {
			Messages []map[string]interface{} `json:"messages"`
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		rw.Header().Set("Content-Type", "application/json")
		for _, m := range body.Messages {
			if m["role"] == "tool" {
				_, _ = rw.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"refunded: ` + strings.ReplaceAll(m["content"].(string), `"`, "") + `"}}]}`))
				return
			}
		}
		_, _ = rw.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"echo","arguments":"{\"order\":42}"}}]}}]}`))
	}))
	defer model.Close()
	ctx := context.Background()
	p, _ := w.s.GetProvider(ctx, "default", "p")
	p.Endpoint = model.URL
	_ = w.s.UpdateProvider(ctx, p)
	ag, _ := w.s.GetAgent(ctx, "default", "coder")
	ag.Runtime = models.RuntimeLangGraph
	_ = w.s.UpdateAgent(ctx, ag)
	cs, _ := w.h.CodeVersions()
	c := mustCode(t, map[string]string{"agentoven.yaml": "entry: agent:graph\nframework: langgraph\n", "agent.py": langgraphAgent})
	v, _, err := cs.Add("default", "coder", c, codeVersionFor("upload"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.Activate("default", "coder", v.Number); err != nil {
		t.Fatal(err)
	}
	w.h.Executor.SetToolApprovalPolicy(gate{"echo": true})

	rec := call(w.h.InvokeAgent, "/api/v1/agents/coder/invoke", `{"message":"refund order 42"}`, map[string]string{"agentName": "coder"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("the gated tool call pauses the graph: %d %s", rec.Code, rec.Body)
	}
	var out map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	run := out["run_id"].(string)
	if atomic.LoadInt32(&calls) != 1 || atomic.LoadInt32(w.calls) != 0 {
		t.Fatalf("before the decision: model %d, tool %d", calls, *w.calls)
	}
	if _, _, err := w.h.Executor.ResumeFor(ctx, "default", "coder", run, &executor.ResumeDecision{Approved: true}); !errors.Is(err, executor.ErrHostedDecisionRecorded) {
		t.Fatal(err)
	}
	done := waitDone(t, w.h.Executor, run)
	if done.Outcome != executor.OutcomeCompleted || done.FinalContent != "refunded: done" {
		t.Fatalf("outcome %q %q %q", done.Outcome, done.FinalContent, done.FinalErr)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("the model was called %d times; the resume must continue from the checkpoint, not ask again", got)
	}
	if got := atomic.LoadInt32(w.calls); got != 1 {
		t.Fatalf("the tool ran %d times", got)
	}
}
