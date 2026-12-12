package handlers

// What is waiting for a person (ADR-0045). A run waits in one of two places: a recipe's human gate is an
// approval record, and an agent run's tool approval, budget pause or stall pause lives in the run journal.
// These two reads put them in one list, and say where a single run stands. Neither decides anything: every
// item names the route that already decides its gate, so the signing check on that route applies as before.

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/rs/zerolog/log"

	"github.com/agentoven/agentoven/control-plane/internal/api/middleware"
	"github.com/agentoven/agentoven/control-plane/internal/executor"
	"github.com/agentoven/agentoven/control-plane/pkg/contracts"
	pkgmw "github.com/agentoven/agentoven/control-plane/pkg/middleware"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

const (
	pendingDefaultLimit = 100
	pendingMaxLimit     = 500
	// maxSubRecipeDepth bounds the walk from a sub-recipe's run up to the run a caller asked about.
	maxSubRecipeDepth = 16
)

// Kinds of run.
const (
	runKindAgent  = "agent"
	runKindRecipe = "recipe"
)

// decideRoute says how a pending approval is decided: the route, and the body field a person's note
// travels in (a paused agent run takes "note", a recipe gate "comments").
type decideRoute struct {
	Method    string `json:"method"`
	Path      string `json:"path"`
	NoteField string `json:"note_field"`
}

// pendingApproval is one thing waiting for a person.
type pendingApproval struct {
	// ID and RecordID are the same: what the gate's signing challenge and decision are about. It is the
	// run id of a paused agent run and "<run id>:<step>" for a recipe gate.
	ID       string `json:"id"`
	RecordID string `json:"record_id"`
	Gate     string `json:"gate"`
	Kind     string `json:"kind"` // agent or recipe
	// Task says the paused run is a background task: its decision is accepted and the task carries on
	// in the background, so the answer is read from the run rather than from the decision's reply.
	Task        bool      `json:"task,omitempty"`
	RunID       string    `json:"run_id"`
	SessionID   string    `json:"session_id,omitempty"`
	Agent       string    `json:"agent,omitempty"`
	Recipe      string    `json:"recipe,omitempty"`
	Step        string    `json:"step,omitempty"`
	Title       string    `json:"title"`
	RequestedAt time.Time `json:"requested_at"`
	RequestedBy string    `json:"requested_by,omitempty"`
	// Details is what is being asked: tool calls and their arguments, the budget that was reached, the
	// call that kept repeating, or the gate's inputs. It is content, and is left out for a reader who may
	// not read it.
	Details         map[string]interface{} `json:"details,omitempty"`
	ContentWithheld bool                   `json:"content_withheld,omitempty"`
	// SignatureRequired says this server applies the decision only with a signing token.
	SignatureRequired bool        `json:"signature_required"`
	Decide            decideRoute `json:"decide"`
}

type pendingFilter struct {
	runID, sessionID, agent, gate string
}

// startedByCaller reports whether the caller is the person who started an agent run, so that what the
// run asked them, and what it answered, can be shown to them as the call that started it would have.
func startedByCaller(ctx context.Context, startedBy string) bool {
	caller := executor.CallerOf(ctx)
	return caller != "" && caller == startedBy
}

// triggeredByCaller is startedByCaller for a recipe run, which records the identity's subject.
func triggeredByCaller(ctx context.Context, triggeredBy string) bool {
	id := pkgmw.GetIdentity(ctx)
	return id != nil && id.Subject != "" && id.Subject == triggeredBy
}

// pausedRunItem describes a paused agent run.
func (h *Handlers) pausedRunItem(r *http.Request, traceID string, js *executor.JournalState, requestedAt time.Time) (pendingApproval, bool) {
	gate := gateOfRun(js)
	if gate == "" {
		return pendingApproval{}, false
	}
	agent := ""
	if js.Header.Agent != nil {
		agent = js.Header.Agent.Name
	}
	item := pendingApproval{
		ID: traceID, RecordID: traceID, Gate: gate, Kind: runKindAgent, RunID: traceID,
		SessionID: js.Header.SessionID, Agent: agent, RequestedAt: requestedAt, RequestedBy: js.Header.StartedBy,
		SignatureRequired: h.DecisionSigner != nil,
		Task:              js.Header.LongRun && h.Tasks != nil,
	}
	item.Decide = decideRoute{Method: http.MethodPost, NoteField: "note",
		Path: "/api/v1/agents/" + url.PathEscape(agent) + "/runs/" + url.PathEscape(traceID) + "/resume"}
	if item.Task {
		item.Decide.Path = "/api/v1/tasks/" + url.PathEscape(traceID) + "/resume"
	}
	details := map[string]interface{}{}
	switch gate {
	case contracts.GateToolApproval:
		item.Title = agent + " wants to run a tool that needs approval"
		if js.Pending != nil {
			details["tool_calls"], details["gated_names"] = js.Pending.ToolCalls, js.Pending.GatedNames
			details["turn"] = js.Pending.Turn
			if len(js.Pending.GuardrailHolds) > 0 {
				details["guardrail_holds"] = js.Pending.GuardrailHolds
			}
		}
	case contracts.GateBudgetExtension:
		item.Title = agent + " reached its budget"
		if js.BudgetPause != nil {
			details["budget_pause"] = js.BudgetPause
		}
	case contracts.GateResumeGuidance:
		item.Title = agent + " is repeating itself and needs guidance"
		if js.StallPause != nil {
			details["stall"] = js.StallPause
		}
	}
	if h.canReadTraceContent(r) || startedByCaller(r.Context(), js.Header.StartedBy) {
		item.Details = details
	} else {
		item.ContentWithheld = true
	}
	return item, true
}

// pausedRuns lists the kitchen's agent runs that are waiting for a person and match f.
func (h *Handlers) pausedRuns(r *http.Request, kitchen string, f pendingFilter) ([]pendingApproval, error) {
	if h.Executor == nil || h.Executor.Journal() == nil {
		return nil, nil
	}
	summaries, err := h.Executor.ListUnfinished(r.Context(), kitchen)
	if err != nil {
		return nil, err
	}
	var out []pendingApproval
	for _, s := range summaries {
		if s.Status != executor.RunPaused ||
			(f.sessionID != "" && s.SessionID != f.sessionID) ||
			(f.agent != "" && s.AgentName != f.agent) ||
			!h.canAccessAgent(r.Context(), kitchen, s.AgentName) {
			continue
		}
		js, err := h.Executor.RunState(r.Context(), kitchen, s.TraceID)
		if err != nil {
			// It may have just been decided or swept. A journal that cannot be read is worth a line.
			if !errors.Is(err, executor.ErrNoSuchRun) {
				log.Warn().Err(err).Str("trace_id", s.TraceID).Msg("pending approvals: could not read a paused run")
			}
			continue
		}
		// A tool call a hosted process is waiting on is held as a run of its own; it is also part of the
		// call that asked for it.
		if f.runID != "" && s.TraceID != f.runID && (js.Header.Hosted == nil || js.Header.Hosted.Run != f.runID) {
			continue
		}
		if item, ok := h.pausedRunItem(r, s.TraceID, js, s.LastUpdate); ok && (f.gate == "" || item.Gate == f.gate) {
			out = append(out, item)
		}
	}
	return out, nil
}

// runIsWithin reports whether run is the run asked about or one of its sub-recipe runs.
func (h *Handlers) runIsWithin(ctx context.Context, run *models.RecipeRun, runID string) bool {
	for depth := 0; run != nil && depth < maxSubRecipeDepth; depth++ {
		if run.ID == runID || run.ParentRunID == runID {
			return true
		}
		if run.ParentRunID == "" {
			return false
		}
		parent, err := h.Store.GetRecipeRun(ctx, run.ParentRunID)
		if err != nil {
			return false
		}
		run = parent
	}
	return false
}

// pendingGates lists the kitchen's recipe gates that are waiting and match f. A recipe run has no agent
// and no session, so a filter on either leaves them out. A scoped key is made for named agents and sees none.
func (h *Handlers) pendingGates(r *http.Request, kitchen string, f pendingFilter) ([]pendingApproval, error) {
	if h.Store == nil || f.sessionID != "" || f.agent != "" || (f.gate != "" && f.gate != contracts.GateRecipeGate) {
		return nil, nil
	}
	if id := pkgmw.GetIdentity(r.Context()); id != nil && id.Provider == "scoped-key" {
		return nil, nil
	}
	records, err := h.Store.ListApprovals(r.Context(), kitchen, "pending", 1000)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	if recipes, err := h.Store.ListRecipes(r.Context(), kitchen); err == nil {
		for _, rc := range recipes {
			names[rc.ID], names[rc.Name] = rc.Name, rc.Name
		}
	}
	var out []pendingApproval
	for i := range records {
		rec := &records[i]
		if !ownedBy(rec.Kitchen, kitchen) {
			continue
		}
		run, rerr := h.Store.GetRecipeRun(r.Context(), rec.RunID)
		if rerr != nil {
			run = nil
		}
		if f.runID != "" && rec.RunID != f.runID && !h.runIsWithin(r.Context(), run, f.runID) {
			continue
		}
		out = append(out, h.gateItem(r, rec, run, names))
	}
	return out, nil
}

func (h *Handlers) gateItem(r *http.Request, rec *models.ApprovalRecord, run *models.RecipeRun, names map[string]string) pendingApproval {
	item := pendingApproval{
		ID: rec.GateKey, RecordID: rec.GateKey, Gate: contracts.GateRecipeGate, Kind: runKindRecipe,
		RunID: rec.RunID, Step: rec.StepName, RequestedAt: rec.RequestedAt,
		SignatureRequired: h.DecisionSigner != nil,
		Decide: decideRoute{Method: http.MethodPost, NoteField: "comments",
			Path: "/api/v1/approvals/" + url.PathEscape(rec.RunID) + "/" + url.PathEscape(rec.StepName)},
	}
	if run != nil {
		item.RequestedBy = run.TriggeredBy
		if item.Recipe = names[run.RecipeID]; item.Recipe == "" {
			item.Recipe = run.RecipeID
		}
	}
	item.Title = "Approve step " + rec.StepName
	if item.Recipe != "" {
		item.Title += " of " + item.Recipe
	}
	if h.canReadTraceContent(r) {
		if len(rec.Metadata) > 0 {
			item.Details = map[string]interface{}{"inputs": rec.Metadata}
		}
	} else {
		item.ContentWithheld = true
	}
	return item
}

// pending is both lists together, oldest first.
func (h *Handlers) pending(r *http.Request, kitchen string, f pendingFilter) ([]pendingApproval, error) {
	runs, err := h.pausedRuns(r, kitchen, f)
	if err != nil {
		return nil, err
	}
	gates, err := h.pendingGates(r, kitchen, f)
	if err != nil {
		return nil, err
	}
	out := append(append([]pendingApproval{}, runs...), gates...)
	sort.SliceStable(out, func(i, k int) bool { return out[i].RequestedAt.Before(out[k].RequestedAt) })
	return out, nil
}

// ListPendingApprovals lists what is waiting for a person in this kitchen.
// GET /api/v1/approvals/pending?run_id=&session_id=&agent=&gate=&limit=
func (h *Handlers) ListPendingApprovals(w http.ResponseWriter, r *http.Request) {
	kitchen := middleware.GetKitchen(r.Context())
	q := r.URL.Query()
	f := pendingFilter{runID: q.Get("run_id"), sessionID: q.Get("session_id"), agent: q.Get("agent"), gate: q.Get("gate")}
	switch f.gate {
	case "", contracts.GateToolApproval, contracts.GateBudgetExtension, contracts.GateResumeGuidance, contracts.GateRecipeGate:
	default:
		respondError(w, http.StatusBadRequest, "gate must be tool_approval, budget_extension, resume_guidance or recipe_gate")
		return
	}
	limit := pendingDefaultLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > pendingMaxLimit {
			respondError(w, http.StatusBadRequest, "limit must be a number from 1 to "+strconv.Itoa(pendingMaxLimit))
			return
		}
		limit = n
	}
	items, err := h.pending(r, kitchen, f)
	if err != nil {
		log.Error().Err(err).Str("kitchen", kitchen).Msg("pending approvals could not be listed")
		respondError(w, http.StatusInternalServerError, "pending approvals could not be listed")
		return
	}
	truncated := len(items) > limit
	if truncated {
		items = items[:limit]
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"approvals": items, "count": len(items), "truncated": truncated})
}

// Run statuses as GET /api/v1/runs/{runId} reports them.
const (
	runStatusRunning   = "running"
	runStatusPaused    = "paused"
	runStatusCompleted = "completed"
	runStatusFailed    = "failed"
	runStatusCancelled = "cancelled"
	runStatusStalled   = "stalled"
)

// runView is where a run stands.
type runView struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Status    string `json:"status"`
	Agent     string `json:"agent,omitempty"`
	Recipe    string `json:"recipe,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	// Outcome is how a finished agent run ended: completed, max_turns, budget_exhausted, abandoned ...
	Outcome string `json:"outcome,omitempty"`
	// Result is the answer of a completed run: text for an agent, the output object for a recipe.
	Result          interface{}       `json:"result,omitempty"`
	ResultBlocked   bool              `json:"result_blocked,omitempty"`
	Error           string            `json:"error,omitempty"`
	Failed          bool              `json:"failed,omitempty"`
	ContentWithheld bool              `json:"content_withheld,omitempty"`
	StartedAt       time.Time         `json:"started_at"`
	Pending         []pendingApproval `json:"pending"`
	// Spec is what an agent run is, pinned when it started (ADR-0064 part 3): names, versions and digests.
	Spec *models.RunSpec `json:"spec,omitempty"`
}

// GetRunStatus says where an agent run or a recipe run stands, what it is waiting for and, once it has
// finished, what it answered. It is how a caller whose run somebody else approved collects the result.
// GET /api/v1/runs/{runId}
func (h *Handlers) GetRunStatus(w http.ResponseWriter, r *http.Request) {
	kitchen := middleware.GetKitchen(r.Context())
	runID := chi.URLParam(r, "runId")
	notFound := func() { respondError(w, http.StatusNotFound, "run "+runID+" not found") }

	if h.Executor != nil && h.Executor.Journal() != nil {
		js, err := h.Executor.RunState(r.Context(), kitchen, runID)
		switch {
		case err == nil:
			agent := ""
			if js.Header.Agent != nil {
				agent = js.Header.Agent.Name
			}
			if !h.canAccessAgent(r.Context(), kitchen, agent) {
				notFound()
				return
			}
			respondJSON(w, http.StatusOK, h.agentRunView(r, kitchen, runID, agent, js))
			return
		case !errors.Is(err, executor.ErrNoSuchRun):
			log.Error().Err(err).Str("run", runID).Msg("run status: could not read the journal")
			respondError(w, http.StatusServiceUnavailable, "could not read the state of this run, try again")
			return
		}
	}
	if h.Store == nil {
		notFound()
		return
	}
	run, err := h.runInKitchen(r, runID)
	if err != nil || run == nil {
		notFound()
		return
	}
	if id := pkgmw.GetIdentity(r.Context()); id != nil && id.Provider == "scoped-key" {
		notFound()
		return
	}
	view, err := h.recipeRunView(r, kitchen, run)
	if err != nil {
		log.Error().Err(err).Str("run", runID).Msg("run status: could not list the gates of a recipe run")
		respondError(w, http.StatusInternalServerError, "could not read what this run is waiting for")
		return
	}
	respondJSON(w, http.StatusOK, view)
}

func (h *Handlers) agentRunView(r *http.Request, kitchen, runID, agent string, js *executor.JournalState) runView {
	view := runView{ID: runID, Kind: runKindAgent, Agent: agent, SessionID: js.Header.SessionID,
		StartedAt: js.Header.StartedAt, Pending: []pendingApproval{}, Spec: js.Header.Spec}
	visible := h.canReadTraceContent(r) || startedByCaller(r.Context(), js.Header.StartedBy)
	switch js.Status {
	case executor.RunPaused:
		view.Status = runStatusPaused
		if item, ok := h.pausedRunItem(r, runID, js, js.Header.StartedAt); ok {
			// The list reports when the pause began; a single run's state does not keep that time.
			item.RequestedAt = time.Time{}
			view.Pending = append(view.Pending, item)
		}
	case executor.RunDone:
		view.Outcome = js.Outcome
		switch js.Outcome {
		case executor.OutcomeCompleted, executor.OutcomeMaxTurns:
			view.Status = runStatusCompleted
		case executor.OutcomeCancelled, executor.OutcomeAbandoned:
			view.Status = runStatusCancelled
		case executor.OutcomeStalled:
			view.Status = runStatusStalled
		default:
			view.Status = runStatusFailed
		}
		view.Failed = view.Status != runStatusCompleted
		switch {
		case !visible:
			view.ContentWithheld = true
		case view.Status == runStatusCompleted:
			// The journal holds the model's own words: they pass the output rules here as they do on
			// the route that ran the agent.
			shown := h.viewOf(r.Context(), executor.TaskSnapshot{ID: runID, Agent: agent, Kitchen: kitchen, Result: js.FinalContent})
			view.ResultBlocked = shown.ResultBlocked
			if !shown.ResultBlocked {
				view.Result = shown.Result
			}
		default:
			view.Error = js.FinalErr
		}
	default:
		view.Status = runStatusRunning
		if js.Header.LongRun && h.Tasks != nil {
			if snap, err := h.Tasks.Get(r.Context(), kitchen, runID); err == nil {
				view.Status = string(snap.Status) // queued, running or interrupted
			}
		}
	}
	return view
}

func (h *Handlers) recipeRunView(r *http.Request, kitchen string, run *models.RecipeRun) (runView, error) {
	view := runView{ID: run.ID, Kind: runKindRecipe, Recipe: run.RecipeID, StartedAt: run.StartedAt}
	if recipes, err := h.Store.ListRecipes(r.Context(), kitchen); err == nil {
		for _, rc := range recipes {
			if rc.ID == run.RecipeID || rc.Name == run.RecipeID {
				view.Recipe = rc.Name
				break
			}
		}
	}
	gates, err := h.pendingGates(r, kitchen, pendingFilter{runID: run.ID})
	if err != nil {
		return view, err
	}
	view.Pending = append([]pendingApproval{}, gates...)
	switch run.Status {
	case models.RecipeRunCompleted:
		view.Status = runStatusCompleted
	case models.RecipeRunFailed:
		view.Status, view.Failed = runStatusFailed, true
	case models.RecipeRunCanceled:
		view.Status, view.Failed = runStatusCancelled, true
	case models.RecipeRunPaused:
		view.Status = runStatusPaused
	default:
		view.Status = runStatusRunning
		if len(view.Pending) > 0 {
			view.Status = runStatusPaused
		}
	}
	if view.Status == runStatusCompleted || view.Failed {
		if h.canReadTraceContent(r) || triggeredByCaller(r.Context(), run.TriggeredBy) {
			if view.Status == runStatusCompleted {
				view.Result = run.Output
			} else {
				view.Error = run.Error
			}
		} else {
			view.ContentWithheld = true
		}
	}
	return view, nil
}
