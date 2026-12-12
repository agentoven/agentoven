package handlers

import (
	"encoding/json"
	"errors"
	"net/http"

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
	runID, out, err := h.Workers.Start(r.Context(), agent, resolved, message, sessionID)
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
