package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// Worker runs (ADR-0064 part 7). The agent's own code runs in a worker; the control plane drives the run. The
// run is an ordinary journal run marked Worker: its spec is pinned at start, the worker writes its effects and
// saved state to it, and a tool call that needs a person pauses the run itself, durably. The worker exits; when
// somebody decides, the decision is recorded on the run and a new step is dispatched, on any instance, possibly
// weeks later, on the same code version. Nothing holds a request open while a person thinks (gap E3).

// WorkerRun marks a run whose logic is the agent's own code.
type WorkerRun struct {
	CodeVersion string `json:"code_version,omitempty"`
	Framework   string `json:"framework,omitempty"`
	// Check marks the deploy-time replay check (ADR-0064 part 4.7): a scripted model answers, and tool calls are
	// recorded with a stand-in result and never run.
	Check bool `json:"check,omitempty"`
}

// WorkerDecision is a person's decision on a worker run's paused tool calls.
type WorkerDecision struct {
	Approved bool      `json:"approved"`
	Note     string    `json:"note,omitempty"`
	CallIDs  []string  `json:"call_ids"`
	At       time.Time `json:"at"`
}

// HostedApprovalPending is the kind a durable (worker) tool call gets when it needs a person: the run is paused,
// the worker saves its place and exits.
const HostedApprovalPending = "approval_pending"

// ErrNotWorkerRun is returned for a worker operation on a run that is not a worker run.
var ErrNotWorkerRun = errors.New("executor: not a worker run")

// SetWorkerResumer installs what dispatches a new step once a person has decided on a worker run's pause.
func (e *Executor) SetWorkerResumer(fn func(kitchen, traceID string)) { e.workerResumer = fn }

// StartWorkerRun journals a new worker run of agent with its pinned spec and returns its id.
func (e *Executor) StartWorkerRun(ctx context.Context, traceID string, agent *models.Agent, resolved *models.ResolvedIngredients, spec *models.RunSpec, input, sessionID string) error {
	return e.startWorkerRun(ctx, traceID, agent, resolved, spec, input, sessionID, false)
}

// StartWorkerCheck journals a deploy-time replay check of agent's code (ADR-0064 part 4.7).
func (e *Executor) StartWorkerCheck(ctx context.Context, traceID string, agent *models.Agent, resolved *models.ResolvedIngredients, spec *models.RunSpec, input string) error {
	return e.startWorkerRun(ctx, traceID, agent, resolved, spec, input, "", true)
}

func (e *Executor) startWorkerRun(ctx context.Context, traceID string, agent *models.Agent, resolved *models.ResolvedIngredients, spec *models.RunSpec, input, sessionID string, check bool) error {
	if e.journal == nil {
		return fmt.Errorf("executor: a worker run needs a journal")
	}
	if _, ok := e.journal.(EffectJournal); !ok {
		return fmt.Errorf("executor: this journal cannot hold a worker's run record")
	}
	w := &WorkerRun{Framework: string(agent.Runtime), Check: check}
	if spec != nil {
		w.CodeVersion = spec.CodeVersion
	}
	user := models.ChatMessage{Role: "user", Content: input}
	return e.journal.Start(ctx, JournalHeader{
		TraceID: traceID, Kitchen: agent.Kitchen, Agent: agent, Resolved: resolved, UserMessage: input,
		SessionID: sessionID, StartedAt: time.Now().UTC(), StartedBy: startedBy(ctx), Schema: journalSchema,
		InitialMessages: []models.ChatMessage{user}, Spec: spec, Worker: w,
	})
}

// FinishWorkerRun records how a worker run ended.
func (e *Executor) FinishWorkerRun(ctx context.Context, traceID, outcome, content string, runErr error) error {
	return e.journal.MarkOutcome(ctx, traceID, outcome, content, runErr)
}

// pauseWorkerRun pauses a worker run on one tool call that needs a person.
func (e *Executor) pauseWorkerRun(ctx context.Context, js *JournalState, tc ToolCall, gated []string, holds []GuardrailHold) error {
	rawArgs, _ := json.Marshal(tc.Arguments)
	var asked models.ToolCallResult
	asked.ID, asked.Type = tc.ID, "function"
	asked.Function.Name, asked.Function.Arguments = tc.Name, string(rawArgs)
	msgs := []models.ChatMessage{
		{Role: "user", Content: js.Header.UserMessage},
		{Role: "assistant", ToolCalls: []models.ToolCallResult{asked}},
	}
	if err := e.journal.MarkPaused(ctx, js.Header.TraceID, PendingApproval{Turn: 1, ToolCalls: []ToolCall{tc}, GatedNames: gated, GuardrailHolds: holds}, msgs); err != nil {
		return err
	}
	e.pausedFor(ctx, &runState{traceID: js.Header.TraceID, agent: js.Header.Agent}, PauseApproval)
	e.auditRun(ctx, js.Header.Kitchen, "tool.worker_call_paused", map[string]interface{}{
		"agent": js.Header.Agent.Name, "run": js.Header.TraceID, "trace_id": js.Header.TraceID, "tool": tc.Name,
	})
	return nil
}

// decideWorker records a person's decision on a paused worker run and asks for a new step. The claim is the
// journal's, so two decisions cannot both win.
func (e *Executor) decideWorker(ctx context.Context, js *JournalState, decision *ResumeDecision) error {
	traceID := js.Header.TraceID
	if js.Status != RunPaused || js.Pending == nil {
		return fmt.Errorf("executor: run %s is not waiting for a decision", traceID)
	}
	if decision == nil {
		return fmt.Errorf("executor: run %s is paused, a ResumeDecision is required", traceID)
	}
	if decision.Extend != nil {
		return fmt.Errorf("executor: run %s is paused on a tool call; it has no budget to extend", traceID)
	}
	claimed, err := e.journal.ClaimResume(ctx, traceID, nil)
	if err != nil {
		return err
	}
	if !claimed {
		return fmt.Errorf("executor: run %s is already being resumed", traceID)
	}
	d := WorkerDecision{Approved: decision.Approved, Note: decision.Note, At: time.Now().UTC()}
	for _, tc := range js.Pending.ToolCalls {
		d.CallIDs = append(d.CallIDs, tc.ID)
	}
	if err := e.appendRecord(ctx, traceID, journalRecord{Type: "worker_decision", Time: d.At, WorkerDecision: &d}); err != nil {
		return fmt.Errorf("executor: the decision on run %s was claimed but could not be recorded: %w", traceID, err)
	}
	e.auditRun(ctx, js.Header.Kitchen, "tool.worker_call_decided", map[string]interface{}{
		"agent": js.Header.Agent.Name, "run": traceID, "trace_id": traceID, "approved": decision.Approved,
	})
	if e.workerResumer != nil {
		go e.workerResumer(js.Header.Kitchen, traceID)
	} else {
		log.Warn().Str("run", traceID).Msg("a worker run's decision was recorded but no worker dispatcher is installed to continue it")
	}
	return ErrHostedDecisionRecorded
}

// appendRecord writes one record to either journal.
func (e *Executor) appendRecord(ctx context.Context, traceID string, rec journalRecord) error {
	switch j := e.journal.(type) {
	case *FileJournal:
		return j.append(traceID, rec)
	case *LogJournal:
		return j.appendOne(ctx, traceID, rec)
	}
	return fmt.Errorf("executor: this journal cannot hold a worker's decision")
}

// workerToolCall is the durable path of a brokered call from a worker: exactly once from the control plane's
// side. The call's key is the run, its position and its arguments' digest. A recorded outcome is returned again
// without running anything; a call that started and never finished is not repeated unless the tool is
// idempotent; a call that needs a person pauses the run unless a decision for it is recorded.
func (e *Executor) workerToolCall(ctx context.Context, req HostedToolRequest, tc ToolCall, schema map[string]interface{}, gated []string, holds []GuardrailHold) HostedToolOutcome {
	ej, ok := e.journal.(EffectJournal)
	if !ok {
		return refusal(req, HostedApprovalNeeded, "this server's journal cannot hold a worker's run record")
	}
	js, err := e.journal.Load(ctx, req.Run)
	if err != nil || js.Header.Worker == nil || js.Header.Agent == nil || js.Header.Agent.Name != req.Agent.Name {
		return refusal(req, HostedScopeClosed, "this call does not belong to a worker run of this agent")
	}
	if js.Status == RunDone {
		return refusal(req, HostedScopeClosed, "the run has finished")
	}
	rawArgs, _ := json.Marshal(tc.Arguments)
	key := EffectKey(req.Run, *req.Position, EffectArgsDigest(rawArgs))
	tc.ID = key
	idempotent := toolIdempotent(req.Resolved, tc.Name)
	if prev, _ := ej.FindEffect(ctx, req.Run, key); prev != nil {
		switch {
		case prev.Status != EffectUnknown:
			var res ToolResult
			if json.Unmarshal(prev.Response, &res) != nil {
				res = ToolResult{ToolCallID: req.CallID, Name: tc.Name, IsError: prev.Status == EffectError, Content: string(prev.Response)}
			}
			res.ToolCallID = req.CallID
			return HostedToolOutcome{Result: res, Approval: "recorded"}
		case !idempotent:
			res := ToolResult{ToolCallID: req.CallID, Name: tc.Name, IsError: true,
				Content: "outcome unknown: this call was started and the worker stopped before it finished; it was not repeated because the tool is not marked idempotent"}
			e.recordToolEffect(ctx, ej, req.Run, key, *req.Position, tc.Name, rawArgs, res, false)
			return HostedToolOutcome{Result: res, Kind: "outcome_unknown"}
		}
	}
	if js.Header.Worker.Check {
		res := ToolResult{ToolCallID: req.CallID, Name: tc.Name, Content: "(replay check: the tool was not run)"}
		e.recordToolEffect(ctx, ej, req.Run, key, *req.Position, tc.Name, rawArgs, res, idempotent)
		return HostedToolOutcome{Result: res, Approval: "not_required"}
	}
	runCtx := ctx
	if len(gated) > 0 {
		d := js.WorkerDecision
		decided := d != nil && containsString(d.CallIDs, key)
		switch {
		case !decided:
			if js.Status == RunPaused {
				return HostedToolOutcome{Kind: HostedApprovalPending, Approval: "pending", HeldRun: req.Run,
					Result: ToolResult{ToolCallID: req.CallID, Name: tc.Name, IsError: true, Content: "waiting for a person's approval"}}
			}
			if err := e.pauseWorkerRun(ctx, js, tc, gated, holds); err != nil {
				return refusal(req, HostedApprovalNeeded, "the approval request could not be recorded, so the call was not run")
			}
			return HostedToolOutcome{Kind: HostedApprovalPending, Approval: "pending", HeldRun: req.Run,
				Result: ToolResult{ToolCallID: req.CallID, Name: tc.Name, IsError: true, Content: "this tool call needs a person's approval; the run is paused until somebody decides"}}
		case !d.Approved:
			note := d.Note
			if note == "" {
				note = "no reason given"
			}
			res := ToolResult{ToolCallID: req.CallID, Name: tc.Name, IsError: true, Content: "Human denied this tool call: " + note}
			e.recordToolEffect(ctx, ej, req.Run, key, *req.Position, tc.Name, rawArgs, res, idempotent)
			return HostedToolOutcome{Result: res, Kind: HostedApprovalDenied, Approval: "denied", HeldRun: req.Run}
		}
		runCtx = withGuardrailApproval(ctx)
	}
	// Started, outcome not yet known: a worker that dies now leaves this, and a retry does not repeat the call.
	_, _, _ = ej.RecordEffect(ctx, req.Run, Effect{Key: key, Position: *req.Position, Kind: EffectToolCall, Name: tc.Name,
		ArgsDigest: EffectArgsDigest(rawArgs), Status: EffectUnknown, Idempotent: idempotent})
	res := e.dispatchToolCall(runCtx, req.Agent, tc, schema)
	res.ToolCallID = req.CallID
	e.recordToolEffect(ctx, ej, req.Run, key, *req.Position, tc.Name, rawArgs, res, idempotent)
	approval := "not_required"
	if len(gated) > 0 {
		approval = "approved"
	}
	return HostedToolOutcome{Result: res, Approval: approval}
}

func (e *Executor) recordToolEffect(ctx context.Context, ej EffectJournal, run, key string, pos int, name string, args []byte, res ToolResult, idempotent bool) {
	raw, _ := json.Marshal(res)
	status := EffectOK
	if res.IsError {
		status = EffectError
	}
	if _, _, err := ej.RecordEffect(ctx, run, Effect{Key: key, Position: pos, Kind: EffectToolCall, Name: name,
		ArgsDigest: EffectArgsDigest(args), Status: status, Response: raw, Idempotent: idempotent}); err != nil {
		log.Error().Err(err).Str("run", run).Str("tool", name).Msg("a worker's tool call ran but its outcome could not be recorded")
	}
}

func toolIdempotent(resolved *models.ResolvedIngredients, name string) bool {
	if resolved == nil {
		return false
	}
	for _, t := range resolved.Tools {
		if t.Name == name {
			return t.Idempotent
		}
	}
	return false
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}
