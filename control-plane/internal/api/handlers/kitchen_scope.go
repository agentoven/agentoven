package handlers

import (
	"fmt"
	"net/http"

	"github.com/agentoven/agentoven/control-plane/internal/api/middleware"
	"github.com/agentoven/agentoven/control-plane/internal/executor"
	"github.com/agentoven/agentoven/control-plane/internal/store"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// Resources that are addressed by an id alone (a run id, a gate key) belong to a kitchen all the same.
// The id is not a secret that grants access: a caller in another kitchen who learns it (from a log, an
// export, a link) must be answered exactly as if it did not exist. These helpers are the one place that
// comparison is made for the recipe-run family; TestByIDRoutesAreKitchenScoped walks the routes so a new
// by-id route cannot skip it.

// kitchenOwns reports whether a resource recorded under owner is in the request's kitchen. An empty owner
// is the "default" kitchen (rows written before kitchens were recorded), never a wildcard.
func kitchenOwns(r *http.Request, owner string) bool {
	return ownedBy(owner, middleware.GetKitchen(r.Context()))
}

// ownedBy is kitchenOwns for code that holds the kitchen as a name (a decision describer).
func ownedBy(owner, kitchen string) bool {
	if owner == "" {
		owner = "default"
	}
	return owner == kitchen
}

// runInKitchen loads a recipe run and checks it belongs to the request's kitchen. A run of another
// kitchen is reported as not found.
func (h *Handlers) runInKitchen(r *http.Request, runID string) (*models.RecipeRun, error) {
	run, err := h.Store.GetRecipeRun(r.Context(), runID)
	if err != nil {
		return nil, err
	}
	if !kitchenOwns(r, run.Kitchen) {
		return nil, &store.ErrNotFound{Entity: "recipe run", Key: runID}
	}
	return run, nil
}

// sessionInKitchen loads the session a request names and checks it belongs to the request's kitchen and to the
// agent in the URL. A session of another kitchen or agent is reported as not found.
func (h *Handlers) sessionInKitchen(r *http.Request, sessionID, agentName string) (*models.Session, error) {
	sess, err := h.Sessions.GetSession(r.Context(), sessionID)
	if err != nil {
		return nil, err
	}
	if !kitchenOwns(r, sess.Kitchen) || sess.AgentName != agentName {
		return nil, fmt.Errorf("session %s not found", sessionID)
	}
	return sess, nil
}

// keepsOwnTranscript reports whether a call that names sessionID must run on the control plane's own loop
// even though the agent has a running process. The process of a native agent keeps no conversation: sent
// there, a stored session would be neither read nor extended and the reply would silently have no memory.
// A hosted framework keeps its own memory under the session id, and an id the store does not know is
// such a framework's thread id, so both go to the process.
func (h *Handlers) keepsOwnTranscript(r *http.Request, agent *models.Agent, sessionID string) bool {
	if sessionID == "" || h.Sessions == nil || agent.IsFrameworkNative() {
		return false
	}
	sess, err := h.Sessions.GetSession(r.Context(), sessionID)
	return err == nil && sess != nil
}

// sessionForRun checks the session a request asks a run to continue, before anything runs. A session of
// another kitchen or another agent is reported as not found, the same as one that was never made here. One
// that has ended, or used its max_turns, is refused as the session message route refuses it. An id the
// store does not know is let through: the run starts a new session, and a hosted framework agent uses the
// id as its own thread id. It answers the request itself when it returns false.
func (h *Handlers) sessionForRun(w http.ResponseWriter, r *http.Request, agent *models.Agent, sessionID string) bool {
	if sessionID == "" || h.Sessions == nil {
		return true
	}
	sess, err := h.Sessions.GetSession(r.Context(), sessionID)
	if err != nil || sess == nil {
		return true
	}
	if !kitchenOwns(r, sess.Kitchen) || !executor.SessionBelongsTo(sess, agent) {
		respondError(w, http.StatusNotFound, "session "+sessionID+" not found")
		return false
	}
	if sess.Status != "" && sess.Status != models.SessionActive {
		respondError(w, http.StatusConflict, "session is not active (status: "+string(sess.Status)+")")
		return false
	}
	if sess.MaxTurns > 0 && sess.TurnCount >= sess.MaxTurns {
		respondError(w, http.StatusConflict, "session has reached max turns")
		return false
	}
	return true
}
