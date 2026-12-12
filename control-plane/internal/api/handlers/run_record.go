package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/rs/zerolog/log"

	"github.com/agentoven/agentoven/control-plane/internal/executor"
	"github.com/agentoven/agentoven/control-plane/internal/toolbroker"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// A worker's side of the run record (ADR-0064 part 8). A worker running an agent's own code writes each effect
// (model call, tool call, event) and its saved state to the run's journal, and reads them back to resume or
// replay without running an effect twice. The only credential is the run token the control plane gave the
// worker; it must be for this run.
//
//	POST /api/v1/internal/runs/{runId}/effects           record one effect; the reply is what is recorded for its key
//	GET  /api/v1/internal/runs/{runId}/effects           every effect, in order
//	GET  /api/v1/internal/runs/{runId}/effects/{key}     one effect, or 404
//	PUT  /api/v1/internal/runs/{runId}/state/{name}      save a named state (JSON)
//	GET  /api/v1/internal/runs/{runId}/state/{name}      read it, or 404

type effectRequest struct {
	Position int    `json:"position"`
	Kind     string `json:"kind"`
	Name     string `json:"name,omitempty"`
	// Args are the effect's arguments; the record keeps only their digest. ArgsDigest may be sent instead.
	Args       json.RawMessage    `json:"args,omitempty"`
	ArgsDigest string             `json:"args_digest,omitempty"`
	Status     string             `json:"status"`
	Response   json.RawMessage    `json:"response,omitempty"`
	Usage      *models.TokenUsage `json:"usage,omitempty"`
	Idempotent bool               `json:"idempotent,omitempty"`
}

// runRecordAccess checks the run token against the run in the path and returns the run's effect journal.
func (h *Handlers) runRecordAccess(w http.ResponseWriter, r *http.Request) (executor.EffectJournal, string, bool) {
	runID := chi.URLParam(r, "runId")
	if h.Executor == nil {
		respondError(w, http.StatusServiceUnavailable, "this control plane has no executor")
		return nil, "", false
	}
	ej, ok := h.Executor.Effects()
	if !ok {
		respondError(w, http.StatusNotImplemented, "this control plane's journal cannot hold a worker's run record")
		return nil, "", false
	}
	if h.ToolBroker == nil || !h.ToolBroker.Enabled() {
		respondError(w, http.StatusServiceUnavailable, toolbroker.ErrDisabled.Error())
		return nil, "", false
	}
	tok := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer"))
	c, err := h.ToolBroker.Verify(tok)
	if err != nil {
		w.Header().Set("WWW-Authenticate", `Bearer realm="agentoven-run"`)
		code := http.StatusUnauthorized
		msg := "a valid run token is required"
		if errors.Is(err, toolbroker.ErrExpired) {
			msg = err.Error()
		}
		respondError(w, code, msg)
		return nil, "", false
	}
	// The token is for this run, and the run is the token's agent in the token's kitchen.
	if c.Run != runID {
		respondError(w, http.StatusNotFound, "run "+runID+" not found")
		return nil, "", false
	}
	js, err := h.Executor.RunState(r.Context(), c.Kitchen, runID)
	if err != nil || js.Header.Kitchen != c.Kitchen || js.Header.Agent == nil || js.Header.Agent.Name != c.Agent {
		respondError(w, http.StatusNotFound, "run "+runID+" not found")
		return nil, "", false
	}
	return ej, runID, true
}

func (h *Handlers) RecordRunEffect(w http.ResponseWriter, r *http.Request) {
	ej, runID, ok := h.runRecordAccess(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, executor.MaxEffectBytes+64<<10)
	var req effectRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "the body must be one effect: {position, kind, name, args or args_digest, status, response, usage, idempotent}")
		return
	}
	digest := req.ArgsDigest
	if len(req.Args) > 0 {
		digest = executor.EffectArgsDigest(req.Args)
	}
	if h.Workers != nil && len(req.Response) > 0 {
		// A secret given to the step never reaches the run record, which traces and replay read (Pro).
		if red := h.Workers.Redact(runID, string(req.Response)); red != string(req.Response) {
			if b, err := json.Marshal(red); err == nil && !json.Valid([]byte(red)) {
				req.Response = b
			} else {
				req.Response = json.RawMessage(red)
			}
		}
	}
	e := executor.Effect{Position: req.Position, Kind: req.Kind, Name: req.Name, ArgsDigest: digest,
		Status: req.Status, Response: req.Response, Idempotent: req.Idempotent}
	if req.Usage != nil {
		e.Usage = req.Usage
	}
	stored, recorded, err := ej.RecordEffect(r.Context(), runID, e)
	switch {
	case errors.Is(err, executor.ErrRunFinished):
		respondError(w, http.StatusConflict, err.Error())
		return
	case errors.Is(err, executor.ErrEffectShape), errors.Is(err, executor.ErrEffectTooBig):
		respondError(w, http.StatusBadRequest, err.Error())
		return
	case err != nil:
		log.Error().Err(err).Str("run", runID).Msg("could not record a worker's effect")
		respondError(w, http.StatusInternalServerError, "could not record the effect")
		return
	}
	status := http.StatusCreated
	if !recorded {
		status = http.StatusOK // already recorded: the worker must use this answer
	}
	respondJSON(w, status, map[string]interface{}{"effect": stored, "recorded": recorded})
}

func (h *Handlers) ListRunEffects(w http.ResponseWriter, r *http.Request) {
	ej, runID, ok := h.runRecordAccess(w, r)
	if !ok {
		return
	}
	list, err := ej.ListEffects(r.Context(), runID)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "could not read the run's effects")
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"effects": list})
}

func (h *Handlers) GetRunEffect(w http.ResponseWriter, r *http.Request) {
	ej, runID, ok := h.runRecordAccess(w, r)
	if !ok {
		return
	}
	key := chi.URLParam(r, "key")
	if pos := r.URL.Query().Get("position"); key == "" || key == "by-position" {
		// GET .../effects/by-position?position=N&args_digest=D looks an effect up by what a worker knows.
		n, err := strconv.Atoi(pos)
		if err != nil || n < 0 {
			respondError(w, http.StatusBadRequest, "position must be a number of 0 or more")
			return
		}
		key = executor.EffectKey(runID, n, r.URL.Query().Get("args_digest"))
	}
	e, err := ej.FindEffect(r.Context(), runID, key)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "could not read the run's effects")
		return
	}
	if e == nil {
		respondError(w, http.StatusNotFound, "no effect recorded under "+key)
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"effect": e})
}

// LookupRunEffect finds an effect by what a worker knows: its position and its arguments (the control plane
// computes their digest, so the worker never has to serialise them exactly as Go does).
//
//	POST /api/v1/internal/runs/{runId}/effects/lookup   {"position": N, "args": {...}}
func (h *Handlers) LookupRunEffect(w http.ResponseWriter, r *http.Request) {
	ej, runID, ok := h.runRecordAccess(w, r)
	if !ok {
		return
	}
	var req struct {
		Position int             `json:"position"`
		Args     json.RawMessage `json:"args,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, executor.MaxEffectBytes)).Decode(&req); err != nil || req.Position < 0 {
		respondError(w, http.StatusBadRequest, `body must be {"position": N, "args": ...}`)
		return
	}
	key := executor.EffectKey(runID, req.Position, executor.EffectArgsDigest(req.Args))
	e, err := ej.FindEffect(r.Context(), runID, key)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "could not read the run's effects")
		return
	}
	if e == nil {
		respondError(w, http.StatusNotFound, "no effect recorded at that position for those arguments")
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"effect": e})
}

func (h *Handlers) PutRunState(w http.ResponseWriter, r *http.Request) {
	ej, runID, ok := h.runRecordAccess(w, r)
	if !ok {
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, executor.MaxStateBytes))
	if err != nil {
		respondError(w, http.StatusRequestEntityTooLarge, executor.ErrStateTooBig.Error())
		return
	}
	switch err := ej.PutState(r.Context(), runID, chi.URLParam(r, "name"), raw); {
	case errors.Is(err, executor.ErrRunFinished):
		respondError(w, http.StatusConflict, err.Error())
	case errors.Is(err, executor.ErrStateName), errors.Is(err, executor.ErrStateTooBig):
		respondError(w, http.StatusBadRequest, err.Error())
	case err != nil && strings.Contains(err.Error(), "is not JSON"):
		respondError(w, http.StatusBadRequest, err.Error())
	case err != nil:
		log.Error().Err(err).Str("run", runID).Msg("could not save a worker's state")
		respondError(w, http.StatusInternalServerError, "could not save the state")
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (h *Handlers) GetRunState(w http.ResponseWriter, r *http.Request) {
	ej, runID, ok := h.runRecordAccess(w, r)
	if !ok {
		return
	}
	data, err := ej.GetState(r.Context(), runID, chi.URLParam(r, "name"))
	if err != nil {
		respondError(w, http.StatusInternalServerError, "could not read the state")
		return
	}
	if data == nil {
		respondError(w, http.StatusNotFound, "no state saved under "+chi.URLParam(r, "name"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}
