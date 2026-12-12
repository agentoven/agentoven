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

// ADR-0064 Phase 4's test: a CrewAI crew pauses on a tool call that needs a person, the worker exits, and after the
// decision the crew is replayed: the model's first answer comes from the record and the tool runs once. It needs a
// Python with CrewAI: AGENTOVEN_TEST_CREWAI_PYTHON.

const crewAgent = `
import agentoven_runtime as ao
from crewai import Agent, Task, Crew

def crew():
    clerk = Agent(role="Refunds clerk", goal="Refund the order the customer names", backstory="You refund orders.",
                  llm=ao.model(), tools=ao.tools(), allow_delegation=False, verbose=False, max_iter=4)
    task = Task(description="{input}", expected_output="the refund result", agent=clerk)
    return Crew(agents=[clerk], tasks=[task], verbose=False)
`

func TestACrewAICrewPausesAndIsReplayedWithoutRepeatingATool(t *testing.T) {
	python := os.Getenv("AGENTOVEN_TEST_CREWAI_PYTHON")
	if python == "" {
		t.Skip("set AGENTOVEN_TEST_CREWAI_PYTHON to a Python with crewai")
	}
	w := newWorkerRig(t, crewAgent)
	w.runs.Python = python
	var calls int32
	model := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		atomic.AddInt32(&calls, 1)
		raw := new(strings.Builder)
		var body map[string]interface{}
		_ = json.NewDecoder(req.Body).Decode(&body)
		b, _ := json.Marshal(body["messages"])
		raw.Write(b)
		reply := "Thought: I should refund the order\nAction: echo\nAction Input: {\"order\": 42}"
		if strings.Contains(raw.String(), "Observation: done") {
			reply = "Thought: I now know the final answer\nFinal Answer: refunded: done"
		}
		out, _ := json.Marshal(map[string]interface{}{"choices": []map[string]interface{}{{"message": map[string]string{"role": "assistant", "content": reply}}}})
		rw.Header().Set("Content-Type", "application/json")
		_, _ = rw.Write(out)
	}))
	defer model.Close()
	ctx := context.Background()
	p, _ := w.s.GetProvider(ctx, "default", "p")
	p.Endpoint = model.URL
	_ = w.s.UpdateProvider(ctx, p)
	ag, _ := w.s.GetAgent(ctx, "default", "coder")
	ag.Runtime = models.RuntimeCrewAI
	_ = w.s.UpdateAgent(ctx, ag)
	cs, _ := w.h.CodeVersions()
	v, _, err := cs.Add("default", "coder", mustCode(t, map[string]string{"agentoven.yaml": "entry: agent:crew\nframework: crewai\n", "agent.py": crewAgent}), codeVersionFor("upload"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.Activate("default", "coder", v.Number); err != nil {
		t.Fatal(err)
	}
	w.h.Executor.SetToolApprovalPolicy(gate{"echo": true})

	rec := call(w.h.InvokeAgent, "/api/v1/agents/coder/invoke", `{"message":"refund order 42"}`, map[string]string{"agentName": "coder"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("the gated tool call pauses the crew: %d %s", rec.Code, rec.Body)
	}
	var out map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	run := out["run_id"].(string)
	firstCalls := atomic.LoadInt32(&calls)
	if firstCalls < 1 || atomic.LoadInt32(w.calls) != 0 {
		t.Fatalf("before the decision: model %d, tool %d", firstCalls, *w.calls)
	}
	if _, _, err := w.h.Executor.ResumeFor(ctx, "default", "coder", run, &executor.ResumeDecision{Approved: true}); !errors.Is(err, executor.ErrHostedDecisionRecorded) {
		t.Fatal(err)
	}
	done := waitDone(t, w.h.Executor, run)
	if done.Outcome != executor.OutcomeCompleted || !strings.Contains(done.FinalContent, "refunded: done") {
		t.Fatalf("outcome %q %q %q", done.Outcome, done.FinalContent, done.FinalErr)
	}
	if got := atomic.LoadInt32(w.calls); got != 1 {
		t.Fatalf("the tool ran %d times", got)
	}
	if got := atomic.LoadInt32(&calls); got != firstCalls+1 {
		t.Fatalf("the model was called %d times in all (%d before the pause); the replay must answer the earlier calls from the record", got, firstCalls)
	}
}
