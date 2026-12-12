package worker

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/agentoven/agentoven/control-plane/internal/codeversion"
	"github.com/agentoven/agentoven/control-plane/internal/executor"
	"github.com/agentoven/agentoven/control-plane/internal/store"
	"github.com/agentoven/agentoven/control-plane/internal/toolbroker"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// Outcome is how a step ended.
type Outcome struct {
	Status string `json:"status"` // completed | paused | failed | yield
	Output string `json:"output,omitempty"`
	Error  string `json:"error,omitempty"`
}

// Step outcomes.
const (
	StepCompleted = "completed"
	StepPaused    = "paused"
	StepFailed    = "failed"
	StepYield     = "yield"
)

// ProviderKeys reads a model provider's key when a step starts (community: the worker calls the model directly).
type ProviderKeys interface {
	ProviderKey(ctx context.Context, kitchen, provider string) (string, error)
}

// ModelGateway fronts model calls (Pro): the worker is given the gateway and a credential that opens only it.
type ModelGateway interface {
	EnvFor(agent *models.Agent) (endpoint, token string, ok bool, err error)
}

// Refusals.
var (
	ErrNoCode      = errors.New("the agent has no code version: deploy its code first (agentoven deploy)")
	ErrNoEntry     = errors.New("the agent's code does not name an entry (entry: module:attribute in agentoven.yaml)")
	ErrUnsupported = errors.New("this provider kind cannot be called by a worker yet")
	ErrBusy        = errors.New("a step of this run is already running")
)

// Dispatcher dispatches the steps of worker runs.
type Dispatcher struct {
	Exec      *executor.Executor
	Store     store.Store
	Broker    *toolbroker.Broker
	CodeStore func() (*codeversion.Store, error)
	Host      Host
	// ControlPlaneURL is how a worker reaches the control plane.
	ControlPlaneURL string
	// CacheDir holds extracted code, the runtime and each step's scratch folder.
	CacheDir string
	// Python is the interpreter a worker runs with (AGENTOVEN_WORKER_PYTHON, else python3).
	Python string
	// StepTimeout bounds one step; HeartbeatTimeout ends a step whose worker stopped reporting.
	StepTimeout      time.Duration
	HeartbeatTimeout time.Duration
	Keys             ProviderKeys
	Gateway          ModelGateway
	// DenyRead is the server's data folder, which a sandboxed worker may not read.
	DenyRead string
	// EnvVersion says which code version an environment points at (Pro, ADR-0064 part 4.2: promotion moves the
	// pointer, nothing is rebuilt). nil, or ok=false: the agent's current version.
	EnvVersion func(ctx context.Context, kitchen, agent, env string) (number int, ok bool, err error)
	// Secrets resolves a variable's secret reference when a step starts (Pro, ADR-0064 part 6). nil: the community
	// edition, where a value that names a secret is refused.
	Secrets func(ctx context.Context, kitchen, ref string) (string, error)

	injected map[string][]string // run -> the secret values given to its step in flight, for redaction

	mu       sync.Mutex
	outcomes map[string]*Outcome
	beats    map[string]time.Time
	running  map[string]bool
	codeMu   sync.Mutex
}

func (d *Dispatcher) init() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.outcomes == nil {
		d.outcomes, d.beats, d.running = map[string]*Outcome{}, map[string]time.Time{}, map[string]bool{}
		d.injected = map[string][]string{}
	}
}

// CurrentVersion is the code version new runs of agent use.
func (d *Dispatcher) CurrentVersion(agent *models.Agent) (codeversion.Version, error) {
	if d.CodeStore == nil {
		return codeversion.Version{}, ErrNoCode
	}
	cs, err := d.CodeStore()
	if err != nil {
		return codeversion.Version{}, err
	}
	v, err := cs.Get(agent.Kitchen, agent.Name, 0)
	if errors.Is(err, codeversion.ErrNoVersion) {
		return v, ErrNoCode
	}
	return v, err
}

// Runs reports whether the agent is run by workers: it has code of its own and a current code version.
func (d *Dispatcher) Runs(agent *models.Agent) bool {
	if d == nil || agent == nil || !agent.IsManaged() || !agent.RunsOwnCode() || agent.IsAgenticBot() {
		return false
	}
	_, err := d.CurrentVersion(agent)
	return err == nil
}

// Start begins a run of agent and runs its first step. It returns when the step ends: completed, paused for a
// person, or failed. A paused run continues when somebody decides (Continue).
func (d *Dispatcher) Start(ctx context.Context, agent *models.Agent, resolved *models.ResolvedIngredients, input, sessionID string) (string, Outcome, error) {
	return d.StartIn(ctx, agent, resolved, input, sessionID, "")
}

// StartIn is Start for a run in an environment: the run uses the version the environment points at, and keeps it.
func (d *Dispatcher) StartIn(ctx context.Context, agent *models.Agent, resolved *models.ResolvedIngredients, input, sessionID, env string) (string, Outcome, error) {
	d.init()
	v, err := d.CurrentVersion(agent)
	if err != nil {
		return "", Outcome{}, err
	}
	if env != "" && d.EnvVersion != nil {
		n, ok, err := d.EnvVersion(ctx, agent.Kitchen, agent.Name, env)
		if err != nil {
			return "", Outcome{}, fmt.Errorf("the environment's code version could not be read: %w", err)
		}
		if ok {
			cs, err := d.CodeStore()
			if err != nil {
				return "", Outcome{}, err
			}
			if v, err = cs.Get(agent.Kitchen, agent.Name, n); err != nil {
				return "", Outcome{}, fmt.Errorf("environment %s points at code version %d, which is not stored: %w", env, n, err)
			}
		}
	}
	if v.Manifest.Entry == "" {
		return "", Outcome{}, ErrNoEntry
	}
	var names []string
	if cs, err := d.CodeStore(); err == nil {
		if vars, err := cs.Variables(agent.Kitchen, agent.Name); err == nil {
			for k := range vars {
				names = append(names, k)
			}
		}
	}
	spec := models.BuildRunSpec(agent, resolved, env, v.Digest, names, time.Now())
	runID := uuid.New().String()
	if err := d.Exec.StartWorkerRun(ctx, runID, agent, resolved, spec, input, sessionID); err != nil {
		return "", Outcome{}, err
	}
	out := d.step(ctx, runID, nil)
	return runID, out, nil
}

// Continue dispatches the next step of a run after a person decided on its pause. The caller that started the
// run is gone; the result is read from the run (GET /api/v1/runs/{id}).
func (d *Dispatcher) Continue(kitchen, runID string) {
	d.init()
	ctx := context.Background()
	js, err := d.Exec.RunState(ctx, kitchen, runID)
	if err != nil || js.Header.Worker == nil {
		log.Error().Err(err).Str("run", runID).Msg("worker: a decided run could not be continued")
		return
	}
	out := d.step(ctx, runID, js.WorkerDecision)
	log.Info().Str("run", runID).Str("outcome", out.Status).Msg("worker: step after a decision ended")
}

// Report records the outcome a worker posted for the step in flight.
func (d *Dispatcher) Report(runID string, out Outcome) error {
	d.init()
	switch out.Status {
	case StepCompleted, StepPaused, StepFailed, StepYield:
	default:
		return fmt.Errorf("an outcome is completed, paused, failed or yield")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.running[runID] {
		return fmt.Errorf("no step of run %s is running here", runID)
	}
	o := out
	o.Output, o.Error = redactValues(o.Output, d.injected[runID]), redactValues(o.Error, d.injected[runID])
	d.outcomes[runID] = &o
	d.beats[runID] = time.Now()
	return nil
}

// Heartbeat notes that a run's worker is alive.
func (d *Dispatcher) Heartbeat(runID string) bool {
	d.init()
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.running[runID] {
		return false
	}
	d.beats[runID] = time.Now()
	return true
}

func (d *Dispatcher) step(ctx context.Context, runID string, decision *executor.WorkerDecision) Outcome {
	d.mu.Lock()
	if d.running[runID] {
		d.mu.Unlock()
		return Outcome{Status: StepFailed, Error: ErrBusy.Error()}
	}
	d.running[runID], d.outcomes[runID], d.beats[runID] = true, nil, time.Now()
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.running, runID)
		delete(d.outcomes, runID)
		delete(d.beats, runID)
		delete(d.injected, runID)
		d.mu.Unlock()
	}()

	for attempt := 1; ; attempt++ {
		out := d.runOnce(ctx, runID, decision)
		if out.Status == StepYield && attempt < 50 {
			continue // a platform limit was near: the same mechanism as a pause, with nobody to ask
		}
		d.finish(ctx, runID, out)
		return out
	}
}

func (d *Dispatcher) finish(ctx context.Context, runID string, out Outcome) {
	js, err := d.Exec.Journal().Load(ctx, runID)
	if err != nil {
		log.Error().Err(err).Str("run", runID).Msg("worker: the run could not be read to record its outcome")
		return
	}
	if js.Status == executor.RunDone {
		return
	}
	switch out.Status {
	case StepCompleted:
		err = d.Exec.FinishWorkerRun(ctx, runID, executor.OutcomeCompleted, out.Output, nil)
	case StepPaused:
		if js.Status == executor.RunPaused {
			return // the control plane paused it on the call that needs a person
		}
		err = d.Exec.FinishWorkerRun(ctx, runID, executor.OutcomeFailed, "", errors.New("the worker stopped as paused, but nothing in the run is waiting for a person"))
	default:
		msg := out.Error
		if msg == "" {
			msg = "the step failed"
		}
		err = d.Exec.FinishWorkerRun(ctx, runID, executor.OutcomeFailed, "", errors.New(msg))
	}
	if err != nil {
		log.Error().Err(err).Str("run", runID).Msg("worker: the step's outcome could not be recorded")
	}
}

func (d *Dispatcher) runOnce(ctx context.Context, runID string, decision *executor.WorkerDecision) Outcome {
	js, err := d.Exec.Journal().Load(ctx, runID)
	if err != nil || js.Header.Worker == nil || js.Header.Agent == nil || js.Header.Spec == nil {
		return Outcome{Status: StepFailed, Error: "the run is not a worker run"}
	}
	agent := js.Header.Agent
	digest := js.Header.Spec.CodeVersion
	cs, err := d.CodeStore()
	if err != nil {
		return Outcome{Status: StepFailed, Error: err.Error()}
	}
	version, err := cs.ByDigest(agent.Kitchen, agent.Name, digest)
	if err != nil {
		return Outcome{Status: StepFailed, Error: "the run's code version " + digest + " is no longer stored"}
	}
	codeDir, err := d.ensureCode(cs, agent, digest)
	if err != nil {
		return Outcome{Status: StepFailed, Error: "the code could not be prepared: " + err.Error()}
	}
	runtimeDir, err := InstallRuntime(filepath.Join(d.CacheDir, "runtime"))
	if err != nil {
		return Outcome{Status: StepFailed, Error: "the runtime could not be installed: " + err.Error()}
	}
	if err := os.MkdirAll(filepath.Join(d.CacheDir, "steps"), 0o700); err != nil {
		return Outcome{Status: StepFailed, Error: err.Error()}
	}
	scratch, err := os.MkdirTemp(filepath.Join(d.CacheDir, "steps"), "step-*")
	if err != nil {
		return Outcome{Status: StepFailed, Error: err.Error()}
	}
	defer os.RemoveAll(scratch)

	job := map[string]interface{}{"input": js.Header.UserMessage}
	if decision != nil {
		job["resume"] = map[string]interface{}{"approved": decision.Approved, "note": decision.Note}
	}
	raw, _ := json.Marshal(job)
	jobFile := filepath.Join(scratch, "job.json")
	if err := os.WriteFile(jobFile, raw, 0o600); err != nil {
		return Outcome{Status: StepFailed, Error: err.Error()}
	}

	if d.Broker == nil || !d.Broker.Enabled() {
		return Outcome{Status: StepFailed, Error: "this control plane has no run tokens (the tool broker is off), so a worker cannot reach it"}
	}
	token, closeScope := d.Broker.OpenFor(agent.Kitchen, agent.Name, runID, js.Header.SessionID)
	defer closeScope()

	env, err := d.environment(ctx, js, version, codeDir, jobFile, token)
	if err != nil {
		return Outcome{Status: StepFailed, Error: err.Error()}
	}
	env["PYTHONPATH"] = runtimeDir

	stepCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go d.watch(stepCtx, cancel, runID)

	python := d.Python
	if python == "" {
		python = "python3"
	}
	stderr, runErr := d.Host.Run(stepCtx, Job{RunID: runID, Python: python, Dir: scratch, CodeDir: codeDir, Env: env,
		Timeout: d.StepTimeout, DenyRead: d.DenyRead})
	d.mu.Lock()
	reported := d.outcomes[runID]
	d.outcomes[runID] = nil
	d.mu.Unlock()
	if reported != nil {
		return *reported
	}
	why := "the worker exited without reporting an outcome"
	switch {
	case errors.Is(runErr, ErrTimeout):
		why = "the step ran past its time limit"
	case stepCtx.Err() != nil && ctx.Err() == nil:
		why = "the worker stopped sending heartbeats"
	case runErr != nil:
		why += " (" + runErr.Error() + ")"
	}
	if tail := strings.TrimSpace(stderr); tail != "" {
		if len(tail) > 2000 {
			tail = tail[len(tail)-2000:]
		}
		why += ": " + tail
	}
	return Outcome{Status: StepFailed, Error: why}
}

// watch ends a step whose worker stopped sending heartbeats.
func (d *Dispatcher) watch(ctx context.Context, cancel context.CancelFunc, runID string) {
	limit := d.HeartbeatTimeout
	if limit <= 0 {
		limit = 90 * time.Second
	}
	t := time.NewTicker(limit / 3)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.mu.Lock()
			last := d.beats[runID]
			d.mu.Unlock()
			if time.Since(last) > limit {
				log.Warn().Str("run", runID).Msg("worker: no heartbeat; the step is ended")
				cancel()
				return
			}
		}
	}
}

// ensureCode extracts a code version once, read-only, under the cache.
func (d *Dispatcher) ensureCode(cs *codeversion.Store, agent *models.Agent, digest string) (string, error) {
	d.codeMu.Lock()
	defer d.codeMu.Unlock()
	dir := filepath.Join(d.CacheDir, "code", strings.TrimPrefix(digest, "sha256:"))
	if _, err := os.Stat(filepath.Join(dir, ".complete")); err == nil {
		return filepath.Join(dir, "src"), nil
	}
	_ = os.RemoveAll(dir)
	code, err := cs.Code(agent.Kitchen, agent.Name, digest)
	if err != nil {
		return "", err
	}
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		return "", err
	}
	if err := code.ExtractTo(src); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, ".complete"), []byte(digest), 0o444); err != nil {
		return "", err
	}
	return src, nil
}

// environment is everything a worker is given (ADR-0064 part 7.5): its run, its run-scoped token, the run's
// tools by name and schema (never an endpoint or a credential), its model, and the agent's declared variables.
func (d *Dispatcher) environment(ctx context.Context, js *executor.JournalState, v codeversion.Version, codeDir, jobFile, token string) (map[string]string, error) {
	agent := js.Header.Agent
	framework := v.Manifest.Framework
	if framework == "" {
		framework = string(agent.Runtime)
	}
	env := map[string]string{
		"AGENTOVEN_URL":            strings.TrimRight(d.ControlPlaneURL, "/"),
		"AGENTOVEN_RUN_ID":         js.Header.TraceID,
		"AGENTOVEN_RUN_TOKEN":      token,
		"AGENTOVEN_KITCHEN":        agent.Kitchen,
		"AGENTOVEN_AGENT":          agent.Name,
		"AGENTOVEN_FRAMEWORK":      framework,
		"AGENTOVEN_ENTRY":          v.Manifest.Entry,
		"AGENTOVEN_CODE_DIR":       codeDir,
		"AGENTOVEN_JOB_FILE":       jobFile,
		"AGENTOVEN_CODE_VERSION":   v.Digest,
		"AGENTOVEN_RUN_STARTED_AT": js.Header.StartedAt.UTC().Format(time.RFC3339),
	}
	type toolSpec struct {
		Name        string                 `json:"name"`
		Description string                 `json:"description,omitempty"`
		Schema      map[string]interface{} `json:"schema,omitempty"`
	}
	var tools []toolSpec
	if r := js.Header.Resolved; r != nil {
		for _, t := range r.Tools {
			desc, _ := t.Schema["description"].(string)
			tools = append(tools, toolSpec{Name: t.Name, Description: desc, Schema: t.Schema})
		}
		if r.Prompt != nil {
			text := r.Prompt.Rendered
			if text == "" {
				text = r.Prompt.Template
			}
			env["AGENTOVEN_SYSTEM_PROMPT"] = text
		}
	}
	if env["AGENTOVEN_SYSTEM_PROMPT"] == "" && agent.Description != "" {
		env["AGENTOVEN_SYSTEM_PROMPT"] = agent.Description
	}
	raw, _ := json.Marshal(tools)
	env["AGENTOVEN_TOOLS_JSON"] = string(raw)

	if js.Header.Worker.Check {
		// The replay check: a scripted model on the control plane answers, so the check costs nothing and its
		// answers are the same every time.
		env["AGENTOVEN_MODEL_BASE_URL"] = env["AGENTOVEN_URL"] + "/api/v1/internal/runs/" + js.Header.TraceID + "/scripted-model"
		env["AGENTOVEN_MODEL_API_KEY"] = token
		env["AGENTOVEN_MODEL_NAME"] = "scripted"
	} else if err := d.modelEnv(ctx, agent, js.Header.Resolved, env); err != nil {
		return nil, err
	}

	// The agent's variables: the ones the code declared, plain values (secrets are Pro).
	cs, err := d.CodeStore()
	if err != nil {
		return nil, err
	}
	vars, err := cs.Variables(agent.Kitchen, agent.Name)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, dv := range v.Manifest.Variables {
		val, ok := vars[dv.Name]
		if !ok {
			if dv.Required {
				return nil, fmt.Errorf("%w: %s", codeversion.ErrMissingRequired, dv.Name)
			}
			continue
		}
		if codeversion.IsSecretRef(val) {
			if d.Secrets == nil {
				return nil, fmt.Errorf("variable %s names a secret; secrets are resolved by AgentOven Pro", dv.Name)
			}
			ref, val0 := val, val
			if strings.HasPrefix(ref, "secret://") {
				ref = "vault://" + strings.TrimPrefix(ref, "secret://") // secret://name is the kitchen's named secret
			}
			resolved, err := d.Secrets(ctx, agent.Kitchen, ref)
			if err != nil {
				return nil, fmt.Errorf("variable %s: the secret could not be read: %w", dv.Name, err)
			}
			val = resolved
			// Every use is logged: which agent, run, version and variable, and the reference; never the value.
			d.Exec.AuditRun(ctx, agent.Kitchen, "secret.used", map[string]interface{}{
				"agent": agent.Name, "run": js.Header.TraceID, "trace_id": js.Header.TraceID, "variable": dv.Name,
				"ref": val0, "code_version": v.Digest,
			})
			d.mu.Lock()
			d.injected[js.Header.TraceID] = append(d.injected[js.Header.TraceID], resolved)
			d.mu.Unlock()
		}
		if strings.HasPrefix(dv.Name, "AGENTOVEN_") || dv.Name == "PYTHONPATH" || dv.Name == "PATH" || dv.Name == "HOME" {
			return nil, fmt.Errorf("variable %s would replace a setting of the runtime", dv.Name)
		}
		env[dv.Name] = val
		names = append(names, dv.Name)
	}
	sort.Strings(names)
	env["AGENTOVEN_VARIABLES"] = strings.Join(names, ",")
	return env, nil
}

// modelEnv gives the worker its model: the gateway when one fronts the agent (Pro), else the provider directly
// with its key (community, ADR-0064 part 7.5). Every provider is spoken to through its OpenAI-compatible API.
func (d *Dispatcher) modelEnv(ctx context.Context, agent *models.Agent, resolved *models.ResolvedIngredients, env map[string]string) error {
	provider, model := agent.ModelProvider, agent.ModelName
	if resolved != nil && resolved.Model != nil {
		if resolved.Model.Provider != "" {
			provider = resolved.Model.Provider
		}
		if resolved.Model.Model != "" {
			model = resolved.Model.Model
		}
	}
	if provider == "" {
		return nil // an agent with no model: its code brings its own, outside AgentOven
	}
	if d.Gateway != nil {
		endpoint, token, ok, err := d.Gateway.EnvFor(agent)
		if err != nil {
			return fmt.Errorf("the model gateway could not give this run a credential: %w", err)
		}
		if ok {
			env["AGENTOVEN_MODEL_BASE_URL"] = strings.TrimRight(endpoint, "/")
			env["AGENTOVEN_MODEL_API_KEY"] = token
			env["AGENTOVEN_MODEL_NAME"] = provider + "/" + model
			return nil
		}
	}
	p, err := d.Store.GetProvider(ctx, agent.Kitchen, provider)
	if err != nil {
		return fmt.Errorf("the agent's provider %s could not be read: %w", provider, err)
	}
	base, err := BaseURL(p.Kind, p.Endpoint)
	if err != nil {
		return err
	}
	env["AGENTOVEN_MODEL_BASE_URL"] = base
	env["AGENTOVEN_MODEL_NAME"] = model
	if d.Keys != nil {
		if key, err := d.Keys.ProviderKey(ctx, agent.Kitchen, provider); err == nil {
			env["AGENTOVEN_MODEL_API_KEY"] = key
		} else {
			log.Warn().Err(err).Str("provider", provider).Msg("worker: the provider's key could not be read; the step runs without one")
		}
	}
	return nil
}

// BaseURL is the OpenAI-compatible base address of a provider of a kind.
func BaseURL(kind, endpoint string) (string, error) {
	endpoint = strings.TrimRight(endpoint, "/")
	or := func(def string) string {
		if endpoint != "" {
			return endpoint
		}
		return def
	}
	switch kind {
	case "openai":
		return or("https://api.openai.com/v1"), nil
	case "anthropic":
		return or("https://api.anthropic.com/v1"), nil
	case "gemini":
		return or("https://generativelanguage.googleapis.com/v1beta/openai"), nil
	case "openrouter":
		return or("https://openrouter.ai/api/v1"), nil
	case "ollama":
		return or("http://localhost:11434") + "/v1", nil
	case "litellm":
		if endpoint == "" {
			return "", fmt.Errorf("a litellm provider needs an endpoint")
		}
		return endpoint, nil
	}
	return "", fmt.Errorf("%w: %s", ErrUnsupported, kind)
}

// ReplayFramework reports whether a framework is resumed by replay (and so needs the deploy-time check).
func ReplayFramework(framework string) bool {
	switch strings.ToLower(framework) {
	case "langgraph", "langchain", "deepagents":
		return false
	}
	return true
}

// CheckPauseSafety is the deploy-time replay check (ADR-0064 part 4.7): it runs version n of the agent's code twice
// on one run, against a scripted model and with tool calls recorded but never run. The second run must ask exactly
// what the first asked (every call answered from the record); if it asks something new, a pause of this code cannot
// be resumed by replay, and the version is marked "cannot pause safely". The verdict is stored on the version.
func (d *Dispatcher) CheckPauseSafety(ctx context.Context, agent *models.Agent, resolved *models.ResolvedIngredients, n int) (bool, string, error) {
	d.init()
	cs, err := d.CodeStore()
	if err != nil {
		return false, "", err
	}
	v, err := cs.Get(agent.Kitchen, agent.Name, n)
	if err != nil {
		return false, "", err
	}
	if v.Manifest.Entry == "" {
		return false, "", ErrNoEntry
	}
	ej, ok := d.Exec.Effects()
	if !ok {
		return false, "", fmt.Errorf("this journal cannot hold a worker's run record")
	}
	spec := models.BuildRunSpec(agent, resolved, "", v.Digest, nil, time.Now())
	runID := "check-" + uuid.New().String()
	if err := d.Exec.StartWorkerCheck(ctx, runID, agent, resolved, spec, "AgentOven replay check"); err != nil {
		return false, "", err
	}
	defer func() {
		_ = d.Exec.FinishWorkerRun(context.WithoutCancel(ctx), runID, executor.OutcomeCompleted, "replay check", nil)
	}()

	verdict := func(safe bool, note string) (bool, string, error) {
		if err := cs.SetPauseCheck(agent.Kitchen, agent.Name, n, safe, note); err != nil {
			return safe, note, err
		}
		log.Info().Str("agent", agent.Name).Int("version", n).Bool("pause_safe", safe).Str("note", note).Msg("worker: replay check")
		return safe, note, nil
	}
	first := d.stepOnce(ctx, runID)
	if first.Status != StepCompleted {
		return verdict(false, "the code did not complete against the scripted model: "+first.Error)
	}
	before, _ := ej.ListEffects(ctx, runID)
	second := d.stepOnce(ctx, runID)
	if second.Status != StepCompleted {
		return verdict(false, "the code did not complete when run again: "+second.Error)
	}
	after, _ := ej.ListEffects(ctx, runID)
	if len(after) != len(before) {
		return verdict(false, fmt.Sprintf("run again, the code made %d calls it had not made the first time (a time, a random value or an order that changes between runs); a pause cannot be resumed by replay", len(after)-len(before)))
	}
	if first.Output != second.Output {
		return verdict(false, "run again with the same answers, the code gave a different result")
	}
	return verdict(true, fmt.Sprintf("run twice: the second run was answered from the record (%d calls)", len(after)))
}

// stepOnce runs one step of a run without recording its outcome on the run (the replay check records its own).
func (d *Dispatcher) stepOnce(ctx context.Context, runID string) Outcome {
	d.mu.Lock()
	if d.running[runID] {
		d.mu.Unlock()
		return Outcome{Status: StepFailed, Error: ErrBusy.Error()}
	}
	d.running[runID], d.outcomes[runID], d.beats[runID] = true, nil, time.Now()
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.running, runID)
		delete(d.outcomes, runID)
		delete(d.beats, runID)
		delete(d.injected, runID)
		d.mu.Unlock()
	}()
	return d.runOnce(ctx, runID, nil)
}

// Redact replaces, in s, every secret value given to the run's step in flight, and its common encodings (Pro,
// ADR-0064 part 6.1). It cannot see a value the agent's code transformed first.
func (d *Dispatcher) Redact(runID, s string) string {
	if d == nil {
		return s
	}
	d.init()
	d.mu.Lock()
	vals := append([]string(nil), d.injected[runID]...)
	d.mu.Unlock()
	return redactValues(s, vals)
}

func redactValues(s string, vals []string) string {
	for _, v := range vals {
		if len(v) < 4 {
			continue // too short to tell from ordinary text
		}
		for _, form := range []string{v, base64.StdEncoding.EncodeToString([]byte(v)), base64.RawURLEncoding.EncodeToString([]byte(v)),
			hex.EncodeToString([]byte(v)), url.QueryEscape(v)} {
			if len(form) >= 4 {
				s = strings.ReplaceAll(s, form, "[REDACTED]")
			}
		}
	}
	return s
}
