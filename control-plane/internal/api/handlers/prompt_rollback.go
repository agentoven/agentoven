package handlers

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/rs/zerolog/log"

	"github.com/agentoven/agentoven/control-plane/internal/store"
	"github.com/agentoven/agentoven/control-plane/pkg/middleware"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// RollbackPrompt makes an earlier version current again by saving its template and tags as a new version.
// Nothing is deleted: the versions in between stay in the history, and a rollback can itself be rolled back.
//
//	POST /api/v1/prompts/{promptName}/rollback   {"version": N}
func (h *Handlers) RollbackPrompt(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "promptName")
	kitchen := middleware.GetKitchen(r.Context())

	var req struct {
		Version *int `json:"version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Version == nil {
		respondError(w, http.StatusBadRequest, `body must be {"version": N}`)
		return
	}
	current, err := h.Store.GetPrompt(r.Context(), kitchen, name)
	if err != nil {
		respondPromptStoreError(w, err)
		return
	}
	target, err := h.Store.GetPromptVersion(r.Context(), kitchen, name, *req.Version)
	if err != nil {
		respondPromptStoreError(w, err)
		return
	}
	if target.Version == current.Version {
		respondError(w, http.StatusConflict, "version "+strconv.Itoa(target.Version)+" is already the current version")
		return
	}

	next := *current
	next.Template = target.Template
	next.Variables = target.Variables
	next.Tags = target.Tags
	next.UpdatedAt = time.Now().UTC()

	// The kitchen's validation rules may have changed since that version was written, so it is checked again
	// the same way an edit is.
	settings, _ := h.resolvedKitchenSettings(r.Context(), kitchen)
	var report *models.ValidationReport
	if settings != nil && settings.AutoValidate {
		report, err = h.PromptValidator.Validate(r.Context(), &next, settings)
		if err != nil {
			log.Warn().Err(err).Str("prompt", name).Msg("Validation failed")
		}
		if report != nil {
			for _, issue := range report.Issues {
				if issue.Severity == models.ValidationError {
					respondJSON(w, http.StatusBadRequest, map[string]interface{}{
						"error":  "Prompt validation failed",
						"report": report,
					})
					return
				}
			}
		}
	}

	if err := h.Store.UpdatePrompt(r.Context(), &next); err != nil {
		respondError(w, http.StatusInternalServerError, "could not save the prompt")
		return
	}
	if updated, _ := h.Store.GetPrompt(r.Context(), kitchen, name); updated != nil {
		next = *updated
	}
	log.Info().Str("prompt", name).Int("from_version", current.Version).Int("restored_version", target.Version).
		Int("new_version", next.Version).Str("kitchen", kitchen).Msg("Prompt rolled back")

	resp := map[string]interface{}{"prompt": next, "restored_version": target.Version, "previous_version": current.Version}
	if report != nil {
		resp["validation"] = report
	}
	respondJSON(w, http.StatusOK, resp)
}

func respondPromptStoreError(w http.ResponseWriter, err error) {
	if _, ok := err.(*store.ErrNotFound); ok {
		respondError(w, http.StatusNotFound, err.Error())
		return
	}
	respondError(w, http.StatusInternalServerError, "could not read the prompt")
}
