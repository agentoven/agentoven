package handlers_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/agentoven/agentoven/control-plane/internal/codeversion"
	"github.com/agentoven/agentoven/control-plane/internal/executor"
	"github.com/agentoven/agentoven/control-plane/internal/worker"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// ADR-0064 Phase 3 and 4, end to end on the inline host: an agent's own code runs on a worker the control plane
// drives. A tool call that needs a person pauses the run and the worker exits; a decision later dispatches a new
// step, which replays the code: the model's earlier answer comes from the record and the tool runs once.

const replayAgent = `
import agentoven_runtime as ao

def run(text):
    reply = ao.call_model([{"role": "system", "content": "today is " + ao.now()}, {"role": "user", "content": text}])
    tools = {t.name: t for t in ao.tools()}
    result = tools["echo"](order=42)
    return (reply.get("content") or "") + " | " + result
`

func tgzOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for name, body := range files {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	zw.Close()
	return buf.Bytes()
}

type workerRig struct {
	*brokerRig
	srv        *httptest.Server
	modelCalls *int32
	runs       *worker.Dispatcher
}

func newWorkerRig(t *testing.T, code string) *workerRig {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is needed to run a worker")
	}
	r := newBrokerRig(t)
	var modelCalls int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		atomic.AddInt32(&modelCalls, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"model says hi"}}],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`))
	}))
	t.Cleanup(model.Close)
	ctx := context.Background()
	if err := r.s.CreateProvider(ctx, &models.ModelProvider{Name: "p", Kitchen: "default", Kind: "openai", Endpoint: model.URL, Models: []string{"m"}}); err != nil {
		t.Fatal(err)
	}
	echo := models.ResolvedTool{Name: "echo", Transport: "http", Schema: map[string]interface{}{"type": "object"}}
	if err := r.s.CreateAgent(ctx, &models.Agent{Name: "coder", Kitchen: "default", Status: models.AgentStatusReady, Mode: models.AgentModeManaged,
		Runtime: models.RuntimeCustom, ModelProvider: "p", ModelName: "m",
		ResolvedConfig: &models.ResolvedIngredients{Tools: []models.ResolvedTool{echo}, Model: &models.ResolvedModel{Provider: "p", Kind: "openai", Model: "m", Endpoint: model.URL}}}); err != nil {
		t.Fatal(err)
	}
	cs, err := codeversion.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r.h.CodeStore = cs
	c, err := codeversion.ReadArchive(bytes.NewReader(tgzOf(t, map[string]string{
		"agentoven.yaml": "entry: agent:run\nframework: custom\n", "agent.py": code})))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := cs.Add("default", "coder", c, codeversion.Version{Source: "upload"}); err != nil {
		t.Fatal(err)
	}

	m := chi.NewRouter()
	m.Post("/api/v1/internal/tool-calls", r.h.BrokeredToolCall)
	m.Route("/api/v1/internal/runs/{runId}", func(rt chi.Router) {
		rt.Post("/effects", r.h.RecordRunEffect)
		rt.Get("/effects", r.h.ListRunEffects)
		rt.Post("/effects/lookup", r.h.LookupRunEffect)
		rt.Put("/state/{name}", r.h.PutRunState)
		rt.Get("/state/{name}", r.h.GetRunState)
		rt.Post("/outcome", r.h.ReportRunOutcome)
		rt.Post("/heartbeat", r.h.RunHeartbeat)
		rt.Post("/scripted-model/chat/completions", r.h.ScriptedModel)
	})
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)

	d := &worker.Dispatcher{Exec: r.h.Executor, Store: r.s, Broker: r.b, CodeStore: r.h.CodeVersions,
		Host: &worker.InlineHost{Sandbox: worker.PlatformSandbox()}, ControlPlaneURL: srv.URL, CacheDir: t.TempDir(), Python: python, StepTimeout: time.Minute}
	r.h.Workers = d
	r.h.Executor.SetWorkerResumer(d.Continue)
	return &workerRig{brokerRig: r, srv: srv, modelCalls: &modelCalls, runs: d}
}

func waitDone(t *testing.T, e *executor.Executor, run string) *executor.JournalState {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		js, err := e.RunState(context.Background(), "default", run)
		if err == nil && js.Status == executor.RunDone {
			return js
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the run did not finish")
	return nil
}

func TestAWorkerPausesAndADecisionResumesItWithoutRepeatingAnything(t *testing.T) {
	w := newWorkerRig(t, replayAgent)
	w.h.Executor.SetToolApprovalPolicy(gate{"echo": true})

	rec := call(w.h.InvokeAgent, "/api/v1/agents/coder/invoke", `{"message":"refund order 42"}`, map[string]string{"agentName": "coder"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("a gated tool call pauses the run: %d %s", rec.Code, rec.Body)
	}
	var out map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	run, _ := out["run_id"].(string)
	js, err := w.h.Executor.RunState(context.Background(), "default", run)
	if err != nil || js.Status != executor.RunPaused || js.Pending == nil || js.Pending.ToolCalls[0].Name != "echo" {
		t.Fatalf("the run is paused on the tool call: %+v %v", js, err)
	}
	if atomic.LoadInt32(w.modelCalls) != 1 || atomic.LoadInt32(w.calls) != 0 {
		t.Fatalf("before the decision: model %d, tool %d", *w.modelCalls, *w.calls)
	}
	if js.Header.Spec == nil || js.Header.Spec.Engine != "worker" || !strings.HasPrefix(js.Header.Spec.CodeVersion, "sha256:") {
		t.Fatalf("the run pins its code version: %+v", js.Header.Spec)
	}

	// A person approves; the decision dispatches a new step, which replays the code.
	_, _, err = w.h.Executor.ResumeFor(context.Background(), "default", "coder", run, &executor.ResumeDecision{Approved: true})
	if !errors.Is(err, executor.ErrHostedDecisionRecorded) {
		t.Fatalf("decide: %v", err)
	}
	done := waitDone(t, w.h.Executor, run)
	if done.Outcome != executor.OutcomeCompleted || done.FinalContent != "model says hi | done" {
		t.Fatalf("outcome %q %q %q", done.Outcome, done.FinalContent, done.FinalErr)
	}
	if got := atomic.LoadInt32(w.modelCalls); got != 1 {
		t.Fatalf("the model was called %d times; the replay must answer from the record", got)
	}
	if got := atomic.LoadInt32(w.calls); got != 1 {
		t.Fatalf("the tool ran %d times", got)
	}
	ej, _ := w.h.Executor.Effects()
	effects, _ := ej.ListEffects(context.Background(), run)
	if len(effects) != 2 || effects[0].Kind != executor.EffectModelCall || effects[1].Kind != executor.EffectToolCall || effects[1].Status != executor.EffectOK {
		t.Fatalf("the run record: %+v", effects)
	}
}

func TestADeniedCallIsAnsweredAndTheRunFinishes(t *testing.T) {
	w := newWorkerRig(t, replayAgent)
	w.h.Executor.SetToolApprovalPolicy(gate{"echo": true})
	rec := call(w.h.InvokeAgent, "/api/v1/agents/coder/invoke", `{"message":"refund"}`, map[string]string{"agentName": "coder"})
	var out map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	run, _ := out["run_id"].(string)
	if _, _, err := w.h.Executor.ResumeFor(context.Background(), "default", "coder", run, &executor.ResumeDecision{Approved: false, Note: "not today"}); !errors.Is(err, executor.ErrHostedDecisionRecorded) {
		t.Fatalf("deny: %v", err)
	}
	done := waitDone(t, w.h.Executor, run)
	if done.Outcome != executor.OutcomeCompleted || !strings.Contains(done.FinalContent, "Human denied this tool call: not today") || atomic.LoadInt32(w.calls) != 0 {
		t.Fatalf("denied: %q %q calls=%d", done.Outcome, done.FinalContent, *w.calls)
	}
}

func TestAnUngatedWorkerRunCompletesInOneStep(t *testing.T) {
	w := newWorkerRig(t, replayAgent)
	rec := call(w.h.InvokeAgent, "/api/v1/agents/coder/invoke", `{"message":"hello"}`, map[string]string{"agentName": "coder"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "model says hi | done") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestAFailingWorkerFailsTheRunWithItsError(t *testing.T) {
	w := newWorkerRig(t, "def run(text):\n    raise ValueError('the order service is down')\n")
	rec := call(w.h.InvokeAgent, "/api/v1/agents/coder/invoke", `{"message":"hello"}`, map[string]string{"agentName": "coder"})
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "the order service is down") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

// The conformance probe (ADR-0064 part 10): a worker finds no setting of the server in its environment.
func TestAWorkerSeesNoServerSetting(t *testing.T) {
	t.Setenv("AGENTOVEN_SA_SECRET", "server-secret-value")
	t.Setenv("DATABASE_URL", "postgres://admin:pw@db/agentoven")
	t.Setenv("AGENTOVEN_ADMIN_PASSWORD", "admin-pw")
	probe := `
import os, json
def run(text):
    return json.dumps(sorted(os.environ.keys()))
`
	w := newWorkerRig(t, probe)
	rec := call(w.h.InvokeAgent, "/api/v1/agents/coder/invoke", `{"message":"x"}`, map[string]string{"agentName": "coder"})
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var out struct {
		Response string `json:"response"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	var keys []string
	if err := json.Unmarshal([]byte(out.Response), &keys); err != nil {
		t.Fatalf("probe reply: %s", out.Response)
	}
	for _, k := range keys {
		if k == "AGENTOVEN_SA_SECRET" || k == "DATABASE_URL" || k == "AGENTOVEN_ADMIN_PASSWORD" {
			t.Fatalf("the worker was given the server's %s", k)
		}
		if strings.HasPrefix(k, "AGENTOVEN_") {
			switch k {
			case "AGENTOVEN_URL", "AGENTOVEN_RUN_ID", "AGENTOVEN_RUN_TOKEN", "AGENTOVEN_KITCHEN", "AGENTOVEN_AGENT", "AGENTOVEN_FRAMEWORK",
				"AGENTOVEN_ENTRY", "AGENTOVEN_CODE_DIR", "AGENTOVEN_JOB_FILE", "AGENTOVEN_CODE_VERSION", "AGENTOVEN_RUN_STARTED_AT",
				"AGENTOVEN_TOOLS_JSON", "AGENTOVEN_SYSTEM_PROMPT", "AGENTOVEN_MODEL_BASE_URL", "AGENTOVEN_MODEL_NAME",
				"AGENTOVEN_MODEL_API_KEY", "AGENTOVEN_VARIABLES", "AGENTOVEN_INPUT":
			default:
				t.Fatalf("an unexpected setting reached the worker: %s", k)
			}
		}
	}
}

// A worker agent over A2A (how recipe steps reach it): a gated call answers input-required, the decision
// continues the run, and tasks/get returns the answer.
func TestAWorkerAgentAnswersA2A(t *testing.T) {
	w := newWorkerRig(t, replayAgent)
	w.h.Executor.SetToolApprovalPolicy(gate{"echo": true})
	a2a := func(body string) map[string]interface{} {
		rec := call(w.h.A2AAgentEndpoint, "/agents/coder/a2a", body, map[string]string{"agentName": "coder"})
		var out map[string]interface{}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	state := func(out map[string]interface{}) string {
		res, _ := out["result"].(map[string]interface{})
		st, _ := res["status"].(map[string]interface{})
		s, _ := st["state"].(string)
		return s
	}
	out := a2a(`{"jsonrpc":"2.0","id":1,"method":"tasks/send","params":{"message":{"role":"user","parts":[{"type":"text","text":"refund"}]}}}`)
	if state(out) != "input-required" {
		t.Fatalf("send: %v", out)
	}
	id := out["result"].(map[string]interface{})["id"].(string)
	if _, _, err := w.h.Executor.ResumeFor(context.Background(), "default", "coder", id, &executor.ResumeDecision{Approved: true}); !errors.Is(err, executor.ErrHostedDecisionRecorded) {
		t.Fatal(err)
	}
	waitDone(t, w.h.Executor, id)
	got := a2a(`{"jsonrpc":"2.0","id":2,"method":"tasks/get","params":{"id":"` + id + `"}}`)
	if state(got) != "completed" || !strings.Contains(mustJSON(got), "model says hi | done") {
		t.Fatalf("get: %v", got)
	}
	if e := a2a(`{"jsonrpc":"2.0","id":3,"method":"message/stream","params":{}}`); e["error"] == nil {
		t.Fatalf("an older method is refused: %v", e)
	}
}

func mustJSON(v interface{}) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func mustCode(t *testing.T, files map[string]string) *codeversion.Code {
	t.Helper()
	c, err := codeversion.ReadArchive(bytes.NewReader(tgzOf(t, files)))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func codeVersionFor(source string) codeversion.Version { return codeversion.Version{Source: source} }

// The deploy-time replay check (ADR-0064 part 4.7): code that asks the same things when run again can pause safely;
// code that puts the wall-clock time in its prompt cannot. Neither check calls the real model or runs a tool.
func TestTheReplayCheckFindsCodeThatCannotPauseSafely(t *testing.T) {
	w := newWorkerRig(t, replayAgent)
	ag, _ := w.s.GetAgent(context.Background(), "default", "coder")
	safe, note, err := w.runs.CheckPauseSafety(context.Background(), ag, ag.ResolvedConfig, 1)
	if err != nil || !safe {
		t.Fatalf("deterministic code: %v %s %v", safe, note, err)
	}
	cs, _ := w.h.CodeVersions()
	clock := mustCode(t, map[string]string{"agentoven.yaml": "entry: agent:run\nframework: custom\n", "agent.py": `
import time
import agentoven_runtime as ao
def run(text):
    return ao.call_model([{"role": "user", "content": "the time is %f" % time.time()}]).get("content", "")
`})
	v, _, err := cs.Add("default", "coder", clock, codeVersionFor("upload"))
	if err != nil {
		t.Fatal(err)
	}
	safe, note, err = w.runs.CheckPauseSafety(context.Background(), ag, ag.ResolvedConfig, v.Number)
	if err != nil || safe || !strings.Contains(note, "had not made the first time") {
		t.Fatalf("code with the wall clock in its prompt: %v %s %v", safe, note, err)
	}
	stored, _ := cs.Get("default", "coder", v.Number)
	if stored.PauseSafe == nil || *stored.PauseSafe {
		t.Fatalf("the verdict is stored on the version: %+v", stored)
	}
	if atomic.LoadInt32(w.modelCalls) != 0 || atomic.LoadInt32(w.calls) != 0 {
		t.Fatalf("the check called the real model (%d) or ran a tool (%d)", *w.modelCalls, *w.calls)
	}
}

// Secrets in a worker (Pro, ADR-0064 part 6): a variable that names a secret is resolved when the step starts and
// given to the code, and the value (and its common encodings) never reaches the reply or the run record.
func TestASecretReachesTheCodeButNotTheReplyOrTheRecord(t *testing.T) {
	w := newWorkerRig(t, `
import os, base64
import agentoven_runtime as ao
def run(text):
    pw = os.environ["DB_PASSWORD"]
    ao.call_model([{"role": "user", "content": "connect"}])
    return "password=" + pw + " b64=" + base64.b64encode(pw.encode()).decode()
`)
	w.h.CodeSecretsAllowed = true
	w.runs.Secrets = func(_ context.Context, kitchen, ref string) (string, error) {
		if kitchen != "default" || ref != "vault://orders-db" {
			return "", errors.New("no such secret")
		}
		return "s3cret-orders-pw", nil
	}
	cs, _ := w.h.CodeVersions()
	v, _, err := cs.Add("default", "coder", mustCode(t, map[string]string{
		"agentoven.yaml": "entry: agent:run\nframework: custom\nvariables:\n  - name: DB_PASSWORD\n    secret: true\n    required: true\n",
		"agent.py": `
import os, base64
import agentoven_runtime as ao
def run(text):
    pw = os.environ["DB_PASSWORD"]
    ao.call_model([{"role": "user", "content": "connect"}])
    return "password=" + pw + " b64=" + base64.b64encode(pw.encode()).decode()
`}), codeVersionFor("upload"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.SetVariables("default", "coder", map[string]string{"DB_PASSWORD": "secret://orders-db"}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.Activate("default", "coder", v.Number); err != nil {
		t.Fatal(err)
	}
	rec := call(w.h.InvokeAgent, "/api/v1/agents/coder/invoke", `{"message":"x"}`, map[string]string{"agentName": "coder"})
	body := rec.Body.String()
	if rec.Code != http.StatusOK || strings.Contains(body, "s3cret-orders-pw") || strings.Contains(body, "czNjcmV0LW9yZGVycy1wdw") || !strings.Contains(body, "password=[REDACTED] b64=[REDACTED]") {
		t.Fatalf("%d %s", rec.Code, body)
	}
}
