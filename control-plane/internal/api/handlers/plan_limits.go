package handlers

import (
	"context"
	"fmt"
	"net/http"

	"github.com/rs/zerolog/log"

	"github.com/agentoven/agentoven/control-plane/pkg/middleware"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// The community edition's plan limits (models.CommunityLimits) are enforced here, across the installation: an
// agent or provider past the limit is refused with a message that says how to get more. An edition that reports
// itself as other than community (Pro) enforces its own limits and is not checked here.

func (h *Handlers) communityLimits() *models.PlanLimits {
	if h.ServerInfo == nil || h.ServerInfo.Edition != "community" {
		return nil
	}
	if h.ServerInfo.Limits != nil {
		return h.ServerInfo.Limits
	}
	return models.CommunityLimits()
}

func refuseLimit(w http.ResponseWriter, what string, limit int) {
	respondJSON(w, http.StatusForbidden, map[string]interface{}{
		"error": "plan_limit",
		"message": fmt.Sprintf("The community edition runs at most %d %s, and this installation has reached it. "+
			"More are an AgentOven Pro feature: contact agentoven@techdwarfs.com (https://agentoven.dev/pricing).", limit, what),
		"limit": limit,
	})
}

// countAcross counts something over every kitchen of the installation.
func (h *Handlers) countAcross(ctx context.Context, current string, count func(kitchen string) (int, error)) (int, error) {
	kitchens, err := h.Store.ListKitchens(ctx)
	if err != nil {
		return 0, err
	}
	kitchens = append(kitchens, models.Kitchen{ID: current}) // the request's own kitchen, listed or not
	total := 0
	seen := map[string]bool{}
	for _, k := range kitchens {
		for _, key := range []string{k.ID, k.Name} { // records name a kitchen by its id or its name
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			n, err := count(key)
			if err != nil {
				return 0, err
			}
			total += n
		}
	}
	return total, nil
}

// underAgentLimit reports whether one more agent may be created; it answers the refusal itself.
func (h *Handlers) underAgentLimit(w http.ResponseWriter, r *http.Request) bool {
	l := h.communityLimits()
	if l == nil || l.MaxAgents <= 0 {
		return true
	}
	n, err := h.countAcross(r.Context(), middleware.GetKitchen(r.Context()), func(k string) (int, error) {
		agents, err := h.Store.ListAgents(r.Context(), k)
		live := 0
		for _, a := range agents {
			if a.Status != models.AgentStatusRetired {
				live++
			}
		}
		return live, err
	})
	if err != nil {
		log.Warn().Err(err).Msg("plan limit: agents could not be counted; the create is allowed")
		return true
	}
	if n >= l.MaxAgents {
		refuseLimit(w, "agents", l.MaxAgents)
		return false
	}
	return true
}

// underProviderLimit reports whether one more model provider may be created.
func (h *Handlers) underProviderLimit(w http.ResponseWriter, r *http.Request) bool {
	l := h.communityLimits()
	if l == nil || l.MaxProviders <= 0 {
		return true
	}
	n, err := h.countAcross(r.Context(), middleware.GetKitchen(r.Context()), func(k string) (int, error) {
		p, err := h.Store.ListProviders(r.Context(), k)
		return len(p), err
	})
	if err != nil {
		log.Warn().Err(err).Msg("plan limit: providers could not be counted; the create is allowed")
		return true
	}
	if n >= l.MaxProviders {
		refuseLimit(w, "model providers", l.MaxProviders)
		return false
	}
	return true
}
