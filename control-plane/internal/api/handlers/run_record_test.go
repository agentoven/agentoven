package handlers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/agentoven/agentoven/control-plane/internal/executor"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// ADR-0064 Phase 1: a worker writes its run's record through the control plane, and a resumed or replayed step
// is answered from it, so no effect runs twice.

func recordRouter(r *brokerRig) http.Handler {
	m := chi.NewRouter()
	m.Route("/api/v1/internal/runs/{runId}", func(rt chi.Router) {
		rt.Post("/effects", r.h.RecordRunEffect)
		rt.Get("/effects", r.h.ListRunEffects)
		rt.Get("/effects/{key}", r.h.GetRunEffect)
		rt.Put("/state/{name}", r.h.PutRunState)
		rt.Get("/state/{name}", r.h.GetRunState)
	})
	return m
}

func startWorkerRun(t *testing.T, r *brokerRig, run string) {
	t.Helper()
	j := r.h.Executor.Journal()
	if j == nil {
		t.Fatal("the rig has no journal")
	}
	if err := j.Start(context.Background(), executor.JournalHeader{TraceID: run, Kitchen: "default",
		Agent: &models.Agent{Name: "triager", Kitchen: "default"}, StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func recordCall(t *testing.T, h http.Handler, method, path, tok, body string) (*httptest.ResponseRecorder, map[string]interface{}) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var out map[string]interface{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w, out
}

func effectResponse(out map[string]interface{}) string {
	e, _ := out["effect"].(map[string]interface{})
	raw, _ := json.Marshal(e["response"])
	return string(raw)
}

func TestAWorkerWrittenRecordReplays(t *testing.T) {
	r := newBrokerRig(t)
	h := recordRouter(r)
	startWorkerRun(t, r, "run-w")
	tok, done := r.b.Open("default", "triager", "run-w")
	defer done()
	base := "/api/v1/internal/runs/run-w"

	// The model's first answer is recorded once.
	call := `{"position":0,"kind":"model_call","name":"gpt-4o","args":{"messages":[{"role":"user","content":"refund 42"}]},"status":"ok","response":{"tool_calls":[{"name":"refund","args":{"order":42}}]},"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}`
	w, out := recordCall(t, h, "POST", base+"/effects", tok, call)
	if w.Code != http.StatusCreated || out["recorded"] != true {
		t.Fatalf("first record: %d %s", w.Code, w.Body)
	}
	first := effectResponse(out)

	// A replay of the step makes the same call (same arguments, written differently) and gets the recorded answer.
	again := `{"position":0,"kind":"model_call","name":"gpt-4o","args":{"messages":[ {"content":"refund 42", "role":"user"} ]},"status":"ok","response":{"text":"something else"}}`
	w, out = recordCall(t, h, "POST", base+"/effects", tok, again)
	if w.Code != http.StatusOK || out["recorded"] != false || effectResponse(out) != first {
		t.Fatalf("a repeated key must return what was recorded first: %d %s", w.Code, w.Body)
	}

	// The tool call starts (outcome unknown), then its outcome replaces that; a later write does not.
	w, _ = recordCall(t, h, "POST", base+"/effects", tok, `{"position":1,"kind":"tool_call","name":"refund","args":{"order":42},"status":"unknown"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("unknown: %d %s", w.Code, w.Body)
	}
	w, _ = recordCall(t, h, "POST", base+"/effects", tok, `{"position":1,"kind":"tool_call","name":"refund","args":{"order":42},"status":"ok","response":{"refund_id":"r-1"}}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("outcome after unknown: %d %s", w.Code, w.Body)
	}
	w, out = recordCall(t, h, "POST", base+"/effects", tok, `{"position":1,"kind":"tool_call","name":"refund","args":{"order":42},"status":"ok","response":{"refund_id":"r-2"}}`)
	if out["recorded"] != false || !strings.Contains(effectResponse(out), "r-1") {
		t.Fatalf("the tool must not be recorded as run twice: %s", w.Body)
	}

	// A worker looks an effect up by what it knows: position and argument digest.
	digest := executor.EffectArgsDigest(json.RawMessage(`{"order":42}`))
	w, out = recordCall(t, h, "GET", base+"/effects/by-position?position=1&args_digest="+digest, tok, "")
	if w.Code != 200 || !strings.Contains(effectResponse(out), "r-1") {
		t.Fatalf("lookup: %d %s", w.Code, w.Body)
	}
	if w, _ := recordCall(t, h, "GET", base+"/effects/by-position?position=7&args_digest="+digest, tok, ""); w.Code != http.StatusNotFound {
		t.Fatalf("an effect never recorded is 404, got %d", w.Code)
	}
	w, out = recordCall(t, h, "GET", base+"/effects", tok, "")
	if list, _ := out["effects"].([]interface{}); w.Code != 200 || len(list) != 2 {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}

	// Saved state: the last write wins.
	for _, v := range []string{`{"step":1}`, `{"step":2}`} {
		if w, _ := recordCall(t, h, "PUT", base+"/state/checkpoint", tok, v); w.Code != http.StatusNoContent {
			t.Fatalf("put state: %d %s", w.Code, w.Body)
		}
	}
	w, _ = recordCall(t, h, "GET", base+"/state/checkpoint", tok, "")
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"step":2}` {
		t.Fatalf("state: %d %s", w.Code, w.Body)
	}
	if w, _ := recordCall(t, h, "PUT", base+"/state/bad%20name", tok, `{}`); w.Code != http.StatusBadRequest {
		t.Fatalf("a bad state name: %d", w.Code)
	}
	if w, _ := recordCall(t, h, "PUT", base+"/state/x", tok, `not json`); w.Code != http.StatusBadRequest {
		t.Fatalf("state that is not JSON: %d", w.Code)
	}
	if w, _ := recordCall(t, h, "POST", base+"/effects", tok, `{"position":2,"kind":"payment","status":"ok"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("an unknown kind: %d", w.Code)
	}

	// Once the run is done, nothing more is recorded.
	if err := r.h.Executor.Journal().MarkDone(context.Background(), "run-w", "done", nil); err != nil {
		t.Fatal(err)
	}
	if w, _ := recordCall(t, h, "POST", base+"/effects", tok, `{"position":3,"kind":"event","status":"ok"}`); w.Code != http.StatusConflict {
		t.Fatalf("a finished run: %d %s", w.Code, w.Body)
	}
}

func TestOnlyTheRunsOwnTokenWritesItsRecord(t *testing.T) {
	r := newBrokerRig(t)
	h := recordRouter(r)
	startWorkerRun(t, r, "run-a")
	startWorkerRun(t, r, "run-b")
	tokB, done := r.b.Open("default", "triager", "run-b")
	defer done()
	effect := `{"position":0,"kind":"event","status":"ok"}`
	if w, _ := recordCall(t, h, "POST", "/api/v1/internal/runs/run-a/effects", "", effect); w.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", w.Code)
	}
	if w, _ := recordCall(t, h, "POST", "/api/v1/internal/runs/run-a/effects", "aotc_forged.sig", effect); w.Code != http.StatusUnauthorized {
		t.Fatalf("a forged token: %d", w.Code)
	}
	if w, _ := recordCall(t, h, "POST", "/api/v1/internal/runs/run-a/effects", tokB, effect); w.Code != http.StatusNotFound {
		t.Fatalf("another run's token: %d", w.Code)
	}
	tokOther, done2 := r.b.Open("other", "triager", "run-a")
	defer done2()
	if w, _ := recordCall(t, h, "POST", "/api/v1/internal/runs/run-a/effects", tokOther, effect); w.Code != http.StatusNotFound {
		t.Fatalf("a token for the same run id in another kitchen: %d", w.Code)
	}
	if w, _ := recordCall(t, h, "POST", "/api/v1/internal/runs/run-b/effects", tokB, effect); w.Code != http.StatusCreated {
		t.Fatalf("the run's own token: %d %s", w.Code, w.Body)
	}
}
