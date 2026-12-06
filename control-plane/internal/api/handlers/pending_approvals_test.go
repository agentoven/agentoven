package handlers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agentoven/agentoven/control-plane/internal/api/handlers"
	"github.com/agentoven/agentoven/control-plane/internal/executor"
	"github.com/agentoven/agentoven/control-plane/internal/sessions"
	"github.com/agentoven/agentoven/control-plane/pkg/contracts"
	pkgmw "github.com/agentoven/agentoven/control-plane/pkg/middleware"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

type pendingReply struct {
	Approvals []struct {
		ID                string                 `json:"id"`
		Gate              string                 `json:"gate"`
		Kind              string                 `json:"kind"`
		RunID             string                 `json:"run_id"`
		SessionID         string                 `json:"session_id"`
		Agent             string                 `json:"agent"`
		Step              string                 `json:"step"`
		Details           map[string]interface{} `json:"details"`
		ContentWithheld   bool                   `json:"content_withheld"`
		SignatureRequired bool                   `json:"signature_required"`
		Decide            struct {
			Path      string `json:"path"`
			NoteField string `json:"note_field"`
		} `json:"decide"`
	} `json:"approvals"`
	Count     int  `json:"count"`
	Truncated bool `json:"truncated"`
}

func listPending(t *testing.T, h *handlers.Handlers, kitchen, query string, who *contracts.Identity) (pendingReply, string) {
	t.Helper()
	req := withKitchen(httptest.NewRequest(http.MethodGet, "/api/v1/approvals/pending"+query, nil), kitchen)
	if who != nil {
		req = req.WithContext(pkgmw.SetIdentity(req.Context(), who))
	}
	rec := httptest.NewRecorder()
	h.ListPendingApprovals(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("pending%s: %d %s", query, rec.Code, rec.Body)
	}
	var out pendingReply
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("pending%s: %v: %s", query, err, rec.Body)
	}
	return out, rec.Body.String()
}

func pauseRun(t *testing.T, j executor.Journal, kitchen, id, agent, session string) {
	t.Helper()
	ctx := context.Background()
	if err := j.Start(ctx, executor.JournalHeader{
		TraceID: id, Kitchen: kitchen, Agent: &models.Agent{Name: agent, Kitchen: kitchen}, SessionID: session,
		StartedAt: timeNow(), StartedBy: "ana@x.test", Schema: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if err := j.MarkPaused(ctx, id, executor.PendingApproval{Turn: 1, GatedNames: []string{"refund"},
		ToolCalls: []executor.ToolCall{{ID: "c1", Name: "refund", Arguments: map[string]interface{}{"to": "acct-4111"}}}}, nil); err != nil {
		t.Fatal(err)
	}
}

func seedGate(t *testing.T, h *handlers.Handlers, kitchen, runID, parent, step string) {
	t.Helper()
	ctx := context.Background()
	if err := h.Store.CreateRecipeRun(ctx, &models.RecipeRun{ID: runID, RecipeID: "payout", Kitchen: kitchen,
		Status: models.RecipeRunRunning, ParentRunID: parent, TriggeredBy: "u-ana", StartedAt: timeNow()}); err != nil {
		t.Fatal(err)
	}
	if step == "" {
		return
	}
	if err := h.Store.CreateApproval(ctx, &models.ApprovalRecord{ID: "ap-" + runID, GateKey: runID + ":" + step, RunID: runID,
		StepName: step, Kitchen: kitchen, Status: "pending", RequestedAt: time.Now().UTC(),
		Metadata: map[string]interface{}{"inputs": "pay DE89"}}); err != nil {
		t.Fatal(err)
	}
}

func TestPendingApprovalsListsAgentPausesAndRecipeGatesAndFiltersThem(t *testing.T) {
	h, j := runRig(t)
	pauseRun(t, j, "default", "run-a", "billing", "sess-1")
	pauseRun(t, j, "default", "run-b", "support", "sess-2")
	pauseRun(t, j, "other", "run-x", "billing", "sess-1")
	seedGate(t, h, "default", "parent-run", "", "")
	seedGate(t, h, "default", "child-run", "parent-run", "pay")
	seedGate(t, h, "other", "foreign-run", "", "pay")

	ids := func(query string) string {
		out, _ := listPending(t, h, "default", query, nil)
		got := []string{}
		for _, a := range out.Approvals {
			got = append(got, a.ID)
		}
		return strings.Join(got, ",")
	}
	for query, want := range map[string]string{
		"":                                 "run-a,run-b,child-run:pay",
		"?run_id=run-b":                    "run-b",
		"?session_id=sess-1":               "run-a",
		"?agent=support":                   "run-b",
		"?gate=recipe_gate":                "child-run:pay",
		"?gate=tool_approval":              "run-a,run-b",
		"?run_id=child-run":                "child-run:pay",
		"?run_id=parent-run":               "child-run:pay", // a sub-recipe's gate is the parent run's too
		"?run_id=run-x":                    "",              // another kitchen's
		"?run_id=foreign-run":              "",
		"?session_id=sess-1&agent=support": "",
	} {
		if got := ids(query); got != want {
			t.Errorf("pending%s = %q, want %q", query, got, want)
		}
	}

	out, _ := listPending(t, h, "default", "?run_id=run-a", nil)
	a := out.Approvals[0]
	if a.Gate != contracts.GateToolApproval || a.Kind != "agent" || a.SessionID != "sess-1" || a.Agent != "billing" || a.SignatureRequired ||
		a.Decide.Path != "/api/v1/agents/billing/runs/run-a/resume" || a.Decide.NoteField != "note" || a.Details["tool_calls"] == nil {
		t.Errorf("agent item: %+v", a)
	}
	out, _ = listPending(t, h, "default", "?gate=recipe_gate", nil)
	g := out.Approvals[0]
	if g.Kind != "recipe" || g.Step != "pay" || g.Decide.Path != "/api/v1/approvals/child-run/pay" || g.Decide.NoteField != "comments" || g.Details["inputs"] == nil {
		t.Errorf("gate item: %+v", g)
	}

	out, _ = listPending(t, h, "default", "?limit=1", nil)
	if out.Count != 1 || !out.Truncated {
		t.Errorf("limit: %+v", out)
	}
	for _, bad := range []string{"?limit=0", "?limit=abc", "?gate=promotion"} {
		rec := httptest.NewRecorder()
		h.ListPendingApprovals(rec, withKitchen(httptest.NewRequest(http.MethodGet, "/p"+bad, nil), "default"))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", bad, rec.Code)
		}
	}

	h.SetDecisionSigner(&fakeSigner{signer: "ana"})
	if out, _ = listPending(t, h, "default", "?run_id=run-a", nil); !out.Approvals[0].SignatureRequired {
		t.Error("a server with a signer must say a signature is required")
	}
}

func TestPendingApprovalsWithholdsWhatIsAskedFromAReaderWithoutContentAccess(t *testing.T) {
	h, j := runRig(t)
	pauseRun(t, j, "default", "run-a", "billing", "sess-1")
	seedGate(t, h, "default", "gate-run", "", "pay")
	h.SetTraceContentGuard(func(*http.Request) bool { return false })

	out, body := listPending(t, h, "default", "", &contracts.Identity{Subject: "u-bo", Email: "bo@x.test"})
	if out.Count != 2 {
		t.Fatalf("both must still be listed: %s", body)
	}
	for _, leak := range []string{"4111", "DE89"} {
		if strings.Contains(body, leak) {
			t.Errorf("leaked %q: %s", leak, body)
		}
	}
	for _, a := range out.Approvals {
		if !a.ContentWithheld || a.Details != nil {
			t.Errorf("must say it withheld: %+v", a)
		}
	}

	// The person who started the agent run was shown these calls by the call that paused it.
	_, body = listPending(t, h, "default", "?run_id=run-a", &contracts.Identity{Subject: "u-ana", Email: "ana@x.test"})
	if !strings.Contains(body, "4111") {
		t.Errorf("the starter sees what their own run asks: %s", body)
	}
}

func runStatus(t *testing.T, h *handlers.Handlers, kitchen, id string, who *contracts.Identity) (int, map[string]interface{}) {
	t.Helper()
	req := withChiParam(withKitchen(httptest.NewRequest(http.MethodGet, "/api/v1/runs/"+id, nil), kitchen), "runId", id)
	if who != nil {
		req = req.WithContext(pkgmw.SetIdentity(req.Context(), who))
	}
	rec := httptest.NewRecorder()
	h.GetRunStatus(rec, req)
	out := map[string]interface{}{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestRunStatusSaysWhereAnAgentRunAndARecipeRunStand(t *testing.T) {
	h, j := runRig(t)
	ctx := context.Background()
	pauseRun(t, j, "default", "run-a", "billing", "sess-1")

	code, out := runStatus(t, h, "default", "run-a", nil)
	if code != 200 || out["status"] != "paused" || out["kind"] != "agent" || out["session_id"] != "sess-1" || len(out["pending"].([]interface{})) != 1 {
		t.Fatalf("paused: %d %v", code, out)
	}
	if err := j.MarkDone(ctx, "run-a", "refunded to acct-4111", nil); err != nil {
		t.Fatal(err)
	}
	code, out = runStatus(t, h, "default", "run-a", nil)
	if code != 200 || out["status"] != "completed" || out["result"] != "refunded to acct-4111" || len(out["pending"].([]interface{})) != 0 {
		t.Fatalf("completed: %d %v", code, out)
	}
	h.SetTraceContentGuard(func(*http.Request) bool { return false })
	_, out = runStatus(t, h, "default", "run-a", &contracts.Identity{Subject: "u-bo", Email: "bo@x.test"})
	if out["result"] != nil || out["content_withheld"] != true {
		t.Errorf("another person without content access: %v", out)
	}
	_, out = runStatus(t, h, "default", "run-a", &contracts.Identity{Subject: "u-ana", Email: "ana@x.test"})
	if out["result"] != "refunded to acct-4111" {
		t.Errorf("the starter gets their answer: %v", out)
	}
	if code, _ := runStatus(t, h, "other", "run-a", nil); code != http.StatusNotFound {
		t.Errorf("another kitchen: %d", code)
	}
	if code, _ := runStatus(t, h, "default", "nope", nil); code != http.StatusNotFound {
		t.Errorf("unknown run: %d", code)
	}

	h.SetTraceContentGuard(func(*http.Request) bool { return true })
	seedGate(t, h, "default", "gate-run", "", "pay")
	code, out = runStatus(t, h, "default", "gate-run", nil)
	if code != 200 || out["kind"] != "recipe" || out["status"] != "paused" || len(out["pending"].([]interface{})) != 1 {
		t.Fatalf("recipe gate: %d %v", code, out)
	}
	if code, _ := runStatus(t, h, "other", "gate-run", nil); code != http.StatusNotFound {
		t.Errorf("another kitchen's recipe run: %d", code)
	}
}

// A session id is not a grant. A run must not read or extend a conversation of another kitchen or another
// agent, and a session that is over takes no more runs.
func TestARunRefusesASessionThatIsNotItsOwn(t *testing.T) {
	h, _ := runRig(t)
	h.Sessions = sessions.NewMemorySessionStore()
	ctx := context.Background()
	if err := h.Store.CreateAgent(ctx, &models.Agent{Name: "bot", Kitchen: "default", Status: models.AgentStatusReady, Mode: models.AgentModeManaged}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*models.Session{
		{ID: "other-kitchen", AgentName: "bot", Kitchen: "other", Status: models.SessionActive},
		{ID: "other-agent", AgentName: "payroll", Kitchen: "default", Status: models.SessionActive},
		{ID: "done", AgentName: "bot", Kitchen: "default", Status: models.SessionCompleted},
		{ID: "full", AgentName: "bot", Kitchen: "default", Status: models.SessionActive, MaxTurns: 2, TurnCount: 2},
	} {
		if err := h.Sessions.CreateSession(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[string]int{"other-kitchen": 404, "other-agent": 404, "done": 409, "full": 409} {
		for name, call := range map[string]http.HandlerFunc{"invoke": h.InvokeAgent, "stream": h.StreamInvokeAgent} {
			req := withChiParam(withKitchen(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"message":"hi","session_id":"`+id+`"}`)), "default"), "agentName", "bot")
			rec := httptest.NewRecorder()
			call(rec, req)
			if rec.Code != want {
				t.Errorf("%s with session %q: %d, want %d: %s", name, id, rec.Code, want, rec.Body)
			}
		}
	}

	agent := &models.Agent{Name: "bot", Kitchen: "default"}
	for _, c := range []struct {
		s    models.Session
		want bool
	}{
		{models.Session{Kitchen: "default", AgentName: "bot"}, true},
		{models.Session{Kitchen: "", AgentName: "bot"}, true},
		{models.Session{Kitchen: "default"}, true},
		{models.Session{Kitchen: "other", AgentName: "bot"}, false},
		{models.Session{Kitchen: "default", AgentName: "payroll"}, false},
	} {
		if got := executor.SessionBelongsTo(&c.s, agent); got != c.want {
			t.Errorf("SessionBelongsTo(%+v) = %v", c.s, got)
		}
	}
}
