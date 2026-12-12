package executor_test

import (
	"context"
	"testing"
	"time"

	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// ADR-0064 part 3: a run's spec is pinned when it starts and kept with the run.
func TestARunPinsItsSpecWhenItStarts(t *testing.T) {
	d := &costDriver{replies: loopOf(1, "done"), in: 10, out: 5}
	e, j, _ := journalDirExecutor(t, d, orderGateway())
	a := testAgent()
	a.MaxTurns = 5
	_, trace, err := e.Execute(context.Background(), a, "go", resolvedWithTools(orderTool()), map[string]string{"customer": "c-1"}, false)
	if err != nil {
		t.Fatal(err)
	}
	js, err := j.Load(context.Background(), trace.TraceID)
	if err != nil {
		t.Fatal(err)
	}
	s := js.Header.Spec
	if s == nil {
		t.Fatal("the run has no spec")
	}
	if s.Agent != a.Name || s.Engine != "loop" || len(s.Tools) != 1 || s.Tools[0].Digest == "" || s.Digest == "" {
		t.Fatalf("spec: %+v", s)
	}
	if len(s.Variables) != 1 || s.Variables[0] != "customer" {
		t.Fatalf("the spec records variable names only: %v", s.Variables)
	}
}

func TestTheSpecDigestFollowsWhatTheRunIs(t *testing.T) {
	a := &models.Agent{Name: "a", Kitchen: "k", ModelProvider: "p", ModelName: "m1"}
	res := &models.ResolvedIngredients{
		Prompt: &models.ResolvedPrompt{Name: "sys", Version: 2, Rendered: "be brief"},
		Tools:  []models.ResolvedTool{{Name: "t", Schema: map[string]interface{}{"type": "object"}}},
	}
	one := models.BuildRunSpec(a, res, "", "", nil, time.Now())
	two := models.BuildRunSpec(a, res, "", "", nil, time.Now().Add(time.Hour))
	if one.Digest != two.Digest {
		t.Fatal("the same agent pinned at another time must have the same digest")
	}
	a.ModelName = "m2"
	if models.BuildRunSpec(a, res, "", "", nil, time.Now()).Digest == one.Digest {
		t.Fatal("another model is another spec")
	}
	a.ModelName = "m1"
	res.Prompt.Rendered = "be thorough"
	if models.BuildRunSpec(a, res, "", "", nil, time.Now()).Digest == one.Digest {
		t.Fatal("another prompt is another spec")
	}
	if one.Prompt.Digest == "" || one.Prompt.Version != "2" {
		t.Fatalf("prompt item: %+v", one.Prompt)
	}
	for _, field := range []string{one.Prompt.Name} {
		if field == "be brief" {
			t.Fatal("the spec must not carry the prompt text")
		}
	}
	a.Runtime = models.RuntimeLangGraph
	if models.BuildRunSpec(a, res, "prod", "sha256:abc", nil, time.Now()).Engine != "worker" {
		t.Fatal("an agent with code of its own runs on a worker")
	}
}
