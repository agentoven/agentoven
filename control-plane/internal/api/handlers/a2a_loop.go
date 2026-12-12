package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// a2aOnLoop answers a JSON-RPC call to /agents/{name}/a2a for an agent the control plane's own loop runs
// (ADR-0064 Phase 1: one engine for native agents). It is the gateway's in-process handler with the agent
// fixed to the one in the path: a tasks/send that names another agent in metadata.agent_name is sent to the
// path's agent, so a key that may call one agent cannot reach another through its URL.
func (h *Handlers) a2aOnLoop(w http.ResponseWriter, r *http.Request, agentName string) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		a2aRPCError(w, nil, -32700, "Parse error", err.Error())
		return
	}
	var rpc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rpc); err != nil {
		a2aRPCError(w, nil, -32700, "Parse error", err.Error())
		return
	}
	var method string
	_ = json.Unmarshal(rpc["method"], &method)
	switch method {
	case "tasks/send", "tasks/get", "tasks/cancel":
	default:
		// Older A2A names (message/send, message/stream) and streaming are not answered by the loop; refuse
		// them by name rather than pretend.
		var id interface{}
		_ = json.Unmarshal(rpc["id"], &id)
		a2aRPCError(w, id, -32601, "Method not found: this agent runs on the control plane's own loop, which answers tasks/send, tasks/get and tasks/cancel (A2A 1.0: SendMessage, GetTask, CancelTask)", method)
		return
	}
	if method == "tasks/send" {
		var params map[string]json.RawMessage
		if len(rpc["params"]) > 0 {
			if err := json.Unmarshal(rpc["params"], &params); err != nil {
				var id interface{}
				_ = json.Unmarshal(rpc["id"], &id)
				a2aRPCError(w, id, -32602, "Invalid params", nil)
				return
			}
		}
		if params == nil {
			params = map[string]json.RawMessage{}
		}
		var meta map[string]json.RawMessage
		if len(params["metadata"]) > 0 {
			_ = json.Unmarshal(params["metadata"], &meta)
		}
		if meta == nil {
			meta = map[string]json.RawMessage{}
		}
		meta["agent_name"], _ = json.Marshal(agentName)
		params["metadata"], _ = json.Marshal(meta)
		rpc["params"], _ = json.Marshal(params)
		raw, _ = json.Marshal(rpc)
	}
	r2 := r.Clone(r.Context())
	r2.Body = io.NopCloser(bytes.NewReader(raw))
	r2.ContentLength = int64(len(raw))
	r2.Header.Set("X-AgentOven-Agent", agentName)
	h.A2AEndpoint(w, r2)
}

type a2aGuardrailsKey struct{}

// withA2AGuardrails carries the guardrails an environment's A2A path resolved, so the in-process handler
// applies them instead of the agent's own.
func withA2AGuardrails(ctx context.Context, gr []models.Guardrail) context.Context {
	return context.WithValue(ctx, a2aGuardrailsKey{}, gr)
}

func a2aGuardrailsFrom(ctx context.Context) ([]models.Guardrail, bool) {
	gr, ok := ctx.Value(a2aGuardrailsKey{}).([]models.Guardrail)
	return gr, ok
}
