package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

// A2A 1.0 over JSON-RPC. The gateway and the agents behind it speak the earlier method names
// (tasks/send, tasks/get, tasks/cancel) and task shape; a client written to the 1.0 specification
// (SendMessage, GetTask, CancelTask, TASK_STATE_* states, parts without a type field) is answered
// by translating its call to that shape, running it through the same handlers, and translating
// the answer back. One translation, applied at all three A2A entry points, so the guardrails,
// the cross-kitchen check and the trace record apply to a 1.0 call exactly as they do to the
// older ones. The older methods keep working unchanged: the workflow engine uses them.
//
// What is not offered, and is not advertised on the agent card: streaming
// (SendStreamingMessage, SubscribeToTask), push notification configuration, ListTasks, and the
// extended agent card. A client that asks for one gets the error the specification names.

const (
	a2aErrUnsupportedOperation = -32004
	a2aErrPushNotSupported     = -32003
)

// a2aV1States maps the state names of the earlier shape to the 1.0 enumeration.
var a2aV1States = map[string]string{
	"submitted":      "TASK_STATE_SUBMITTED",
	"working":        "TASK_STATE_WORKING",
	"completed":      "TASK_STATE_COMPLETED",
	"failed":         "TASK_STATE_FAILED",
	"canceled":       "TASK_STATE_CANCELED",
	"cancelled":      "TASK_STATE_CANCELED",
	"input-required": "TASK_STATE_INPUT_REQUIRED",
	"rejected":       "TASK_STATE_REJECTED",
	"auth-required":  "TASK_STATE_AUTH_REQUIRED",
}

// a2aV1 answers a call written to the 1.0 specification and reports whether it did. next is the
// handler of the route the call arrived on; it receives the call in the earlier shape. A call that
// is not 1.0 is left as it was, its body put back for next to read.
func (h *Handlers) a2aV1(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) bool {
	if r.Body == nil {
		return false
	}
	body, ok := readA2ABody(w, r)
	if !ok {
		return true
	}
	r.Body = io.NopCloser(bytes.NewReader(body))

	var env struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		ID     interface{}     `json:"id"`
	}
	if json.Unmarshal(body, &env) != nil {
		return false
	}

	switch env.Method {
	case "SendStreamingMessage", "SubscribeToTask", "ListTasks", "GetExtendedAgentCard":
		a2aRPCError(w, env.ID, a2aErrUnsupportedOperation, "This operation is not supported: "+env.Method,
			"The gateway answers SendMessage, GetTask and CancelTask; the agent card lists what it offers")
		return true
	case "CreateTaskPushNotificationConfig", "GetTaskPushNotificationConfig",
		"ListTaskPushNotificationConfigs", "DeleteTaskPushNotificationConfig":
		a2aRPCError(w, env.ID, a2aErrPushNotSupported, "Push notifications are not supported", nil)
		return true
	case "SendMessage", "GetTask", "CancelTask":
	default:
		return false
	}

	legacy := map[string]interface{}{"jsonrpc": "2.0", "id": env.ID}
	switch env.Method {
	case "SendMessage":
		params, err := a2aV1SendParams(env.Params)
		if err != nil {
			a2aRPCError(w, env.ID, -32602, "Invalid params", err.Error())
			return true
		}
		legacy["method"], legacy["params"] = "tasks/send", params
	case "GetTask":
		legacy["method"], legacy["params"] = "tasks/get", a2aV1IDParams(env.Params)
	case "CancelTask":
		legacy["method"], legacy["params"] = "tasks/cancel", a2aV1IDParams(env.Params)
	}
	legacyBody, _ := json.Marshal(legacy)

	r2 := r.Clone(r.Context())
	r2.Body = io.NopCloser(bytes.NewReader(legacyBody))
	r2.ContentLength = int64(len(legacyBody))
	buf := newBufferedResponse()
	next(buf, r2)

	// Whatever the earlier handlers answered that is not a JSON-RPC result passes through untouched
	// (errors, a refusal before the call was understood).
	var resp map[string]json.RawMessage
	if json.Unmarshal(buf.body.Bytes(), &resp) != nil || resp["result"] == nil {
		buf.replay(w)
		return true
	}
	var result map[string]interface{}
	if json.Unmarshal(resp["result"], &result) != nil {
		buf.replay(w)
		return true
	}
	out := map[string]interface{}{"jsonrpc": "2.0", "id": env.ID}
	task := a2aV1Task(result)
	if env.Method == "SendMessage" {
		out["result"] = map[string]interface{}{"task": task}
	} else {
		out["result"] = task
	}
	w.Header().Set("Content-Type", "application/a2a+json")
	_ = json.NewEncoder(w).Encode(out)
	return true
}

// a2aV1IDParams carries the task id of a GetTask or CancelTask call over.
func a2aV1IDParams(params json.RawMessage) map[string]interface{} {
	var p struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(params, &p)
	return map[string]interface{}{"id": p.ID}
}

// a2aV1SendParams turns SendMessage parameters into the tasks/send parameters.
func a2aV1SendParams(params json.RawMessage) (map[string]interface{}, error) {
	var p struct {
		Message struct {
			MessageID string                   `json:"messageId"`
			ContextID string                   `json:"contextId"`
			TaskID    string                   `json:"taskId"`
			Role      string                   `json:"role"`
			Parts     []map[string]interface{} `json:"parts"`
		} `json:"message"`
		Configuration struct {
			ReturnImmediately bool `json:"returnImmediately"`
		} `json:"configuration"`
		Metadata map[string]interface{} `json:"metadata"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	if len(p.Message.Parts) == 0 {
		return nil, errNoParts
	}
	var parts []map[string]interface{}
	for _, part := range p.Message.Parts {
		parts = append(parts, a2aV1ToLegacyPart(part))
	}
	id := p.Message.TaskID
	if id == "" {
		id = uuid.NewString()
	}
	out := map[string]interface{}{
		"id":      id,
		"message": map[string]interface{}{"role": "user", "parts": parts},
	}
	if p.Message.ContextID != "" {
		out["contextId"] = p.Message.ContextID
	}
	if p.Configuration.ReturnImmediately {
		out["configuration"] = map[string]interface{}{"blocking": false}
	}
	if p.Metadata != nil {
		out["metadata"] = p.Metadata
	}
	return out, nil
}

type a2aV1Error string

func (e a2aV1Error) Error() string { return string(e) }

const errNoParts = a2aV1Error("message.parts must hold at least one part")

// a2aV1ToLegacyPart turns a 1.0 part (text, raw, url or data, with filename and mediaType beside
// it) into the part shape the handlers read.
func a2aV1ToLegacyPart(p map[string]interface{}) map[string]interface{} {
	if t, ok := p["text"].(string); ok {
		return map[string]interface{}{"type": "text", "kind": "text", "text": t}
	}
	file := map[string]interface{}{}
	if n, ok := p["filename"].(string); ok && n != "" {
		file["name"] = n
	}
	if m, ok := p["mediaType"].(string); ok && m != "" {
		file["mimeType"] = m
	}
	if raw, ok := p["raw"].(string); ok {
		file["bytes"] = raw
		return map[string]interface{}{"type": "file", "kind": "file", "file": file}
	}
	if u, ok := p["url"].(string); ok {
		file["uri"] = u
		return map[string]interface{}{"type": "file", "kind": "file", "file": file}
	}
	if d, ok := p["data"]; ok {
		return map[string]interface{}{"type": "data", "kind": "data", "data": d}
	}
	return map[string]interface{}{"type": "text", "kind": "text", "text": ""}
}

// a2aV1Task turns a task as the handlers return it into the 1.0 Task.
func a2aV1Task(in map[string]interface{}) map[string]interface{} {
	out := map[string]interface{}{}
	id, _ := in["id"].(string)
	out["id"] = id
	ctxID, _ := in["contextId"].(string)
	if ctxID == "" {
		ctxID = id
	}
	out["contextId"] = ctxID

	status := map[string]interface{}{"state": "TASK_STATE_UNSPECIFIED", "timestamp": time.Now().UTC().Format(time.RFC3339)}
	if st, ok := in["status"].(map[string]interface{}); ok {
		if s, _ := st["state"].(string); s != "" {
			if mapped, known := a2aV1States[strings.ToLower(s)]; known {
				status["state"] = mapped
			}
		}
		if ts, _ := st["timestamp"].(string); ts != "" {
			status["timestamp"] = ts
		}
		if m, ok := st["message"].(map[string]interface{}); ok {
			status["message"] = a2aV1Message(m)
		}
	}
	out["status"] = status

	if arts, ok := in["artifacts"].([]interface{}); ok {
		var list []map[string]interface{}
		for i, a := range arts {
			am, _ := a.(map[string]interface{})
			if am == nil {
				continue
			}
			art := map[string]interface{}{"parts": a2aV1Parts(am["parts"])}
			if aid, _ := am["artifactId"].(string); aid != "" {
				art["artifactId"] = aid
			} else {
				art["artifactId"] = fmt.Sprintf("%s-%d", id, i)
			}
			if n, _ := am["name"].(string); n != "" {
				art["name"] = n
			}
			list = append(list, art)
		}
		if len(list) > 0 {
			out["artifacts"] = list
		}
	}
	if md, ok := in["metadata"].(map[string]interface{}); ok {
		out["metadata"] = md
	}
	return out
}

func a2aV1Message(m map[string]interface{}) map[string]interface{} {
	role := "ROLE_AGENT"
	if r, _ := m["role"].(string); strings.EqualFold(r, "user") || r == "ROLE_USER" {
		role = "ROLE_USER"
	}
	id, _ := m["messageId"].(string)
	if id == "" {
		id = uuid.NewString()
	}
	return map[string]interface{}{"messageId": id, "role": role, "parts": a2aV1Parts(m["parts"])}
}

// a2aV1Parts turns the parts of a result into 1.0 parts.
func a2aV1Parts(v interface{}) []map[string]interface{} {
	list, _ := v.([]interface{})
	out := make([]map[string]interface{}, 0, len(list))
	for _, item := range list {
		p, _ := item.(map[string]interface{})
		if p == nil {
			continue
		}
		switch {
		case p["file"] != nil:
			f, _ := p["file"].(map[string]interface{})
			part := map[string]interface{}{}
			if b, _ := f["bytes"].(string); b != "" {
				part["raw"] = b
			} else if u, _ := f["uri"].(string); u != "" {
				part["url"] = u
			}
			if n, _ := f["name"].(string); n != "" {
				part["filename"] = n
			}
			if m, _ := f["mimeType"].(string); m != "" {
				part["mediaType"] = m
			}
			out = append(out, part)
		case p["data"] != nil:
			out = append(out, map[string]interface{}{"data": p["data"], "mediaType": "application/json"})
		default:
			t, _ := p["text"].(string)
			out = append(out, map[string]interface{}{"text": t})
		}
	}
	return out
}
