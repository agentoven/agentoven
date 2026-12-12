package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/agentoven/agentoven/control-plane/internal/worker"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// invokeOnWorker runs one call of an agent whose code is deployed as versions (ADR-0064 part 7). The answer is
// the first step's outcome: completed with the reply, or paused because a tool call needs a person (the run
// continues on another step once somebody decides; GET /api/v1/runs/{id} reports it).
func (h *Handlers) invokeOnWorker(w http.ResponseWriter, r *http.Request, agent *models.Agent, message, sessionID string, gr []models.Guardrail, tally guardTally) {
	resolved := agent.ResolvedConfig
	if resolved == nil && h.Resolver != nil {
		var err error
		if resolved, err = h.Resolver.Resolve(r.Context(), agent); err != nil {
			respondError(w, http.StatusBadRequest, "the agent's ingredients could not be resolved: "+err.Error())
			return
		}
	}
	runID, out, err := h.Workers.StartIn(r.Context(), agent, resolved, message, sessionID, strings.TrimSpace(r.Header.Get("X-AO-Environment")))
	switch {
	case errors.Is(err, worker.ErrNoEntry):
		respondError(w, http.StatusUnprocessableEntity, err.Error())
		return
	case err != nil:
		log.Error().Err(err).Str("agent", agent.Name).Msg("worker run could not start")
		respondError(w, http.StatusBadGateway, "the agent's run could not start: "+err.Error())
		return
	}
	switch out.Status {
	case worker.StepPaused:
		respondJSON(w, http.StatusAccepted, map[string]interface{}{
			"agent": agent.Name, "run_id": runID, "trace_id": runID, "status": "paused",
			"message": "a tool call needs a person's approval; the run continues once somebody decides",
		})
		return
	case worker.StepCompleted:
	default:
		respondJSON(w, http.StatusBadGateway, map[string]interface{}{
			"agent": agent.Name, "run_id": runID, "trace_id": runID, "status": "failed", "error": out.Error,
		})
		return
	}
	response := out.Output
	if h.Guardrails != nil && len(gr) > 0 {
		eval, gErr := h.Guardrails.EvaluateOutput(r.Context(), gr, response)
		if gErr != nil {
			log.Warn().Err(gErr).Str("agent", agent.Name).Msg("Output guardrail evaluation error")
		} else if !eval.Passed {
			respondJSON(w, http.StatusForbidden, map[string]interface{}{"error": "Output blocked by guardrails", "guardrails": eval.Results})
			return
		} else {
			response = eval.Apply(response)
			h.noteGuardrails(r.Context(), agent.Kitchen, agent.Name, "output", eval)
			tally.add(eval)
		}
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"agent": agent.Name, "response": response, "run_id": runID, "trace_id": runID, "status": "completed",
	})
}

// ReportRunOutcome is a worker telling the control plane how its step ended.
//
//	POST /api/v1/internal/runs/{runId}/outcome   {"status": "completed"|"paused"|"failed"|"yield", "output", "error"}
func (h *Handlers) ReportRunOutcome(w http.ResponseWriter, r *http.Request) {
	_, runID, ok := h.runRecordAccess(w, r)
	if !ok {
		return
	}
	if h.Workers == nil {
		respondError(w, http.StatusServiceUnavailable, "this control plane runs no workers")
		return
	}
	var out worker.Outcome
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&out); err != nil {
		respondError(w, http.StatusBadRequest, `body must be {"status", "output", "error"}`)
		return
	}
	if err := h.Workers.Report(runID, out); err != nil {
		respondError(w, http.StatusConflict, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// RunHeartbeat is a worker saying its step is alive.
//
//	POST /api/v1/internal/runs/{runId}/heartbeat
func (h *Handlers) RunHeartbeat(w http.ResponseWriter, r *http.Request) {
	_, runID, ok := h.runRecordAccess(w, r)
	if !ok {
		return
	}
	if h.Workers == nil || !h.Workers.Heartbeat(runID) {
		respondError(w, http.StatusConflict, "no step of this run is running here")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// a2aOnWorker answers /agents/{name}/a2a for an agent run by workers: tasks/send starts a run and answers with
// its first step (completed, input-required while a person decides, or failed); tasks/get reads the run;
// tasks/cancel ends it. Recipe steps reach agents this way, so a recipe can use a framework agent.
func (h *Handlers) a2aOnWorker(w http.ResponseWriter, r *http.Request, agent *models.Agent) {
	var rpc struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		ID     interface{}     `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
		a2aRPCError(w, nil, -32700, "Parse error", err.Error())
		return
	}
	var p struct {
		ID      string `json:"id"`
		Message struct {
			Parts []struct {
				Type string          `json:"type"`
				Kind string          `json:"kind"`
				Text string          `json:"text"`
				Data json.RawMessage `json:"data"`
			} `json:"parts"`
		} `json:"message"`
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(rpc.Params, &p)
	switch rpc.Method {
	case "tasks/send":
		var texts []string
		for _, part := range p.Message.Parts {
			switch t := part.Type + part.Kind; {
			case t == "" || t == "text" || t == "texttext":
				texts = append(texts, part.Text)
			case strings.Contains(t, "data"):
				texts = append(texts, string(part.Data))
			default:
				a2aRPCError(w, rpc.ID, -32602, "this agent runs its own code and takes text and data parts only", nil)
				return
			}
		}
		text := strings.Join(texts, "\n")
		gr, err := h.guardrailsFor(r.Context(), agent, agent.Guardrails)
		if err != nil {
			a2aRPCError(w, rpc.ID, -32004, "The guardrail policy for this agent could not be applied, so the agent was not run", nil)
			return
		}
		if h.Guardrails != nil && len(gr) > 0 {
			if eval, gErr := h.Guardrails.EvaluateInput(r.Context(), gr, text); gErr == nil && !eval.Passed {
				a2aRPCError(w, rpc.ID, -32001, "Input blocked by guardrails", eval.Results)
				return
			} else if gErr == nil {
				text = eval.Apply(text)
			}
		}
		resolved := agent.ResolvedConfig
		if resolved == nil && h.Resolver != nil {
			if resolved, err = h.Resolver.Resolve(r.Context(), agent); err != nil {
				a2aRPCError(w, rpc.ID, -32003, "the agent's ingredients could not be resolved", err.Error())
				return
			}
		}
		runID, out, err := h.Workers.StartIn(r.Context(), agent, resolved, text, p.SessionID, strings.TrimSpace(r.Header.Get("X-AO-Environment")))
		if err != nil {
			a2aRPCError(w, rpc.ID, -32003, "the agent's run could not start", err.Error())
			return
		}
		a2aResult(w, rpc.ID, h.workerTask(r, agent, gr, runID, out.Status, out.Output, out.Error))
	case "tasks/get":
		js, err := h.Executor.RunState(r.Context(), agent.Kitchen, p.ID)
		if err != nil || js.Header.Worker == nil || js.Header.Agent == nil || js.Header.Agent.Name != agent.Name {
			a2aRPCError(w, rpc.ID, -32001, "Task not found", p.ID)
			return
		}
		gr, _ := h.guardrailsFor(r.Context(), agent, agent.Guardrails)
		status, output, failure := worker.StepFailed, "", js.FinalErr
		switch {
		case js.Status == "paused":
			status = worker.StepPaused
		case js.Status == "running":
			status = "working"
		case js.Outcome == "completed":
			status, output = worker.StepCompleted, js.FinalContent
		case js.Outcome == "cancelled":
			status = "canceled"
		}
		a2aResult(w, rpc.ID, h.workerTask(r, agent, gr, p.ID, status, output, failure))
	case "tasks/cancel":
		js, err := h.Executor.RunState(r.Context(), agent.Kitchen, p.ID)
		if err != nil || js.Header.Worker == nil || js.Header.Agent == nil || js.Header.Agent.Name != agent.Name {
			a2aRPCError(w, rpc.ID, -32001, "Task not found", p.ID)
			return
		}
		if js.Status != "done" {
			_ = h.Executor.FinishWorkerRun(r.Context(), p.ID, "cancelled", "", errors.New("cancelled by the caller"))
		}
		a2aResult(w, rpc.ID, map[string]interface{}{"id": p.ID, "status": map[string]string{"state": "canceled"}})
	default:
		a2aRPCError(w, rpc.ID, -32601, "Method not found: this agent's worker answers tasks/send, tasks/get and tasks/cancel (A2A 1.0: SendMessage, GetTask, CancelTask)", rpc.Method)
	}
}

// workerTask is an A2A task for a worker run, with the output guardrails applied to a completed answer.
func (h *Handlers) workerTask(r *http.Request, agent *models.Agent, gr []models.Guardrail, runID, status, output, failure string) map[string]interface{} {
	state := map[string]string{worker.StepCompleted: "completed", worker.StepPaused: "input-required", "working": "working", "canceled": "canceled"}[status]
	if state == "" {
		state = "failed"
	}
	taskStatus := map[string]interface{}{"state": state}
	task := map[string]interface{}{"id": runID, "status": taskStatus, "metadata": map[string]interface{}{"agent": agent.Name, "run_id": runID}}
	text := func(s string) []map[string]string { return []map[string]string{{"type": "text", "text": s}} }
	switch state {
	case "completed":
		if h.Guardrails != nil && len(gr) > 0 {
			if eval, gErr := h.Guardrails.EvaluateOutput(r.Context(), gr, output); gErr == nil && !eval.Passed {
				taskStatus["state"] = "failed"
				taskStatus["message"] = map[string]interface{}{"role": "agent", "parts": text("Output blocked by guardrails")}
				return task
			} else if gErr == nil {
				output = eval.Apply(output)
			}
		}
		task["artifacts"] = []map[string]interface{}{{"parts": text(output)}}
	case "input-required":
		taskStatus["message"] = map[string]interface{}{"role": "agent", "parts": text("a tool call needs a person's approval; the task continues once somebody decides")}
	case "failed":
		if failure == "" {
			failure = "the step failed"
		}
		taskStatus["message"] = map[string]interface{}{"role": "agent", "parts": text(failure)}
	}
	return task
}

// ScriptedModel answers the model calls of a deploy-time replay check (ADR-0064 part 4.7) with a fixed reply, so
// the check costs nothing and gives the same answers every time. Only a check run's token opens it.
//
//	POST /api/v1/internal/runs/{runId}/scripted-model/chat/completions
func (h *Handlers) ScriptedModel(w http.ResponseWriter, r *http.Request) {
	_, runID, ok := h.runRecordAccess(w, r)
	if !ok {
		return
	}
	js, err := h.Executor.Journal().Load(r.Context(), runID)
	if err != nil || js.Header.Worker == nil || !js.Header.Worker.Check {
		respondError(w, http.StatusNotFound, "only a replay check has a scripted model")
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"id": "scripted", "object": "chat.completion", "model": "scripted",
		"choices": []map[string]interface{}{{"index": 0, "finish_reason": "stop",
			"message": map[string]interface{}{"role": "assistant", "content": "This is the AgentOven replay check's scripted answer."}}},
		"usage": map[string]int{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
	})
}
