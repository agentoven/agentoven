package executor_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/agentoven/agentoven/control-plane/pkg/contracts"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// recordingGuard refuses one tool and records what it saw.
type recordingGuard struct {
	mu     sync.Mutex
	refuse string
	before []contracts.ToolCall
	after  []string
}

func (g *recordingGuard) Before(_ context.Context, c contracts.ToolCall) contracts.ToolGuardDecision {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.before = append(g.before, c)
	if c.Tool == g.refuse {
		return contracts.ToolGuardDecision{Reason: "refund before checking delivery"}
	}
	return contracts.ToolGuardDecision{Allow: true}
}

func (g *recordingGuard) After(_ context.Context, c contracts.ToolCall, result string, isError bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.after = append(g.after, c.Tool+"="+result)
}

// A guard sees every call with its session and arguments; a call it refuses
// never reaches the gateway and the agent sees the reason as the tool error.
func TestAToolCallGuardDecidesEachCallAndSeesItsResult(t *testing.T) {
	d := &scriptedDriver{replies: []turnReply{
		{toolCalls: []models.ToolCallResult{toolCall("1", "lookup_order", map[string]interface{}{"order_id": "A-1"})}},
		{toolCalls: []models.ToolCallResult{toolCall("2", "issue_refund", map[string]interface{}{"order_id": "A-1"})}},
		{content: "done"},
	}}
	gw := newFakeGateway()
	gw.register("lookup_order", func(map[string]interface{}) (string, bool) { return "delivered", false })
	gw.register("issue_refund", func(map[string]interface{}) (string, bool) { return "refunded", false })
	e := newTestExecutor(t, d, gw)
	g := &recordingGuard{refuse: "issue_refund"}
	e.SetToolCallGuard(g)

	refund := orderTool()
	refund.Name = "issue_refund"
	_, trace, err := e.Execute(context.Background(), testAgent(), "refund me", resolvedWithTools(orderTool(), refund), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(gw.calls) != 1 || gw.calls[0] != "lookup_order" {
		t.Fatalf("the refused refund must not reach the gateway: %v", gw.calls)
	}
	refused := trace.Turns[1].ToolResults[0]
	if !refused.IsError || !strings.Contains(refused.Content, "refund before checking delivery") {
		t.Fatalf("the agent sees the guard's reason: %+v", refused)
	}
	if len(g.before) != 2 || g.before[0].Arguments["order_id"] != "A-1" || g.before[0].Session == "" ||
		g.before[0].Session != g.before[1].Session || g.before[0].Kitchen != "default" {
		t.Fatalf("the guard sees each call with its kitchen, session and arguments: %+v", g.before)
	}
	if len(g.after) != 1 || g.after[0] != "lookup_order=delivered" {
		t.Fatalf("the guard sees the outcome of the calls that ran: %v", g.after)
	}
}

// With no guard installed nothing changes.
func TestNoToolCallGuardChangesNothing(t *testing.T) {
	d := &scriptedDriver{replies: []turnReply{
		{toolCalls: []models.ToolCallResult{toolCall("1", "lookup_order", map[string]interface{}{"order_id": "A-1"})}},
		{content: "ok"},
	}}
	gw := newFakeGateway()
	gw.register("lookup_order", func(map[string]interface{}) (string, bool) { return "delivered", false })
	e := newTestExecutor(t, d, gw)
	if _, _, err := e.Execute(context.Background(), testAgent(), "hi", resolvedWithTools(orderTool()), nil, false); err != nil {
		t.Fatal(err)
	}
	if len(gw.calls) != 1 {
		t.Fatalf("calls = %v", gw.calls)
	}
}
