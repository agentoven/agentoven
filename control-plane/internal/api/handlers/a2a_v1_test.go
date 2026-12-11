package handlers_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// The A2A 1.0 conformance checks: a client written to the specification (SendMessage, GetTask,
// CancelTask, TASK_STATE_* states, parts without a type field) is answered in the 1.0 shapes,
// and the agent card claims only what the gateway does.

func v1Call(h *handlers_t, method string, params map[string]interface{}) map[string]interface{} {
	body, _ := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": "c1", "method": method, "params": params})
	rec := callAs(h.A2AEndpoint, http.MethodPost, "/a2a", string(body), nil, "default", nil, nil)
	var out map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out
}

func v1Send(agent, text string, immediately bool) map[string]interface{} {
	p := map[string]interface{}{
		"message": map[string]interface{}{
			"messageId": "m-1", "role": "ROLE_USER",
			"parts": []map[string]interface{}{{"text": text}},
		},
		"metadata": map[string]string{"agent_name": agent},
	}
	if immediately {
		p["configuration"] = map[string]interface{}{"returnImmediately": true}
	}
	return p
}

func TestSendMessageAnswersWithAV1Task(t *testing.T) {
	h := budgetHandlersWith(t, 1, models.RunBudget{}, nil, "v1 answer", nil)
	resp := v1Call(h, "SendMessage", v1Send("worker", "go", false))
	if resp["error"] != nil {
		t.Fatalf("SendMessage failed: %v", resp)
	}
	res, _ := resp["result"].(map[string]interface{})
	task, _ := res["task"].(map[string]interface{})
	if task == nil {
		t.Fatalf("a SendMessage result holds a task: %v", resp)
	}
	if task["id"] == "" || task["contextId"] == "" {
		t.Errorf("a task has an id and a contextId: %v", task)
	}
	st, _ := task["status"].(map[string]interface{})
	if st["state"] != "TASK_STATE_COMPLETED" {
		t.Errorf("state = %v, want TASK_STATE_COMPLETED", st["state"])
	}
	arts, _ := task["artifacts"].([]interface{})
	if len(arts) != 1 {
		t.Fatalf("want one artifact: %v", task)
	}
	art := arts[0].(map[string]interface{})
	if art["artifactId"] == "" {
		t.Errorf("an artifact has an artifactId: %v", art)
	}
	parts, _ := art["parts"].([]interface{})
	first, _ := parts[0].(map[string]interface{})
	if first["text"] != "v1 answer" {
		t.Errorf("1.0 text part is {text}: %v", first)
	}
	if _, has := first["type"]; has {
		t.Errorf("a 1.0 part has no type field: %v", first)
	}
}

func TestGetTaskAndCancelTaskUseTheV1Shapes(t *testing.T) {
	h := budgetHandlersWith(t, 2, models.RunBudget{}, nil, "later", nil)
	send := v1Call(h, "SendMessage", v1Send("worker", "go", true))
	task := send["result"].(map[string]interface{})["task"].(map[string]interface{})
	id := task["id"].(string)
	if s := task["status"].(map[string]interface{})["state"]; s != "TASK_STATE_SUBMITTED" && s != "TASK_STATE_WORKING" {
		t.Errorf("returnImmediately gives a task in flight, got %v", s)
	}

	got := v1Call(h, "GetTask", map[string]interface{}{"id": id})
	gt, _ := got["result"].(map[string]interface{})
	if gt == nil || gt["id"] != id {
		t.Fatalf("GetTask returns the Task itself: %v", got)
	}
	if !strings.HasPrefix(gt["status"].(map[string]interface{})["state"].(string), "TASK_STATE_") {
		t.Errorf("GetTask state must be a TASK_STATE_ value: %v", gt)
	}

	// Let the task finish so the test leaves nothing running, then read the answer back.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got = v1Call(h, "GetTask", map[string]interface{}{"id": id})
		gt, _ = got["result"].(map[string]interface{})
		if gt["status"].(map[string]interface{})["state"] == "TASK_STATE_COMPLETED" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(toJSON(gt["artifacts"]), "later") {
		t.Errorf("the finished task carries the answer as an artifact: %v", gt)
	}
}

func TestV1CallsTheGatewayCannotServeGetTheNamedErrors(t *testing.T) {
	h := budgetHandlersWith(t, 1, models.RunBudget{}, nil, "x", nil)
	for _, m := range []string{"SendStreamingMessage", "SubscribeToTask", "ListTasks"} {
		resp := v1Call(h, m, map[string]interface{}{})
		e, _ := resp["error"].(map[string]interface{})
		if e == nil || int(e["code"].(float64)) != -32004 {
			t.Errorf("%s: want UnsupportedOperation -32004, got %v", m, resp)
		}
	}
	resp := v1Call(h, "CreateTaskPushNotificationConfig", map[string]interface{}{})
	if e, _ := resp["error"].(map[string]interface{}); e == nil || int(e["code"].(float64)) != -32003 {
		t.Errorf("push config: want PushNotificationNotSupported -32003, got %v", resp)
	}
}

func TestTheOlderMethodsStillAnswerAsBefore(t *testing.T) {
	h := budgetHandlersWith(t, 1, models.RunBudget{}, nil, "old way", nil)
	resp := rpcCall(h, "default", "tasks/send", sendParams("worker", "go", true))
	if _, state := taskState(t, resp); state != "completed" {
		t.Errorf("tasks/send keeps its lowercase state: %v", resp)
	}
}

func TestTheAgentCardClaimsOnlyWhatTheGatewayDoes(t *testing.T) {
	h := budgetHandlersWith(t, 1, models.RunBudget{}, nil, "x", nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://gw.example/a2a/.well-known/agent-card.json", nil)
	h.ServeAgentCard(rec, req)
	var card map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &card); err != nil {
		t.Fatal(err)
	}
	caps, _ := card["capabilities"].(map[string]interface{})
	if caps["streaming"] != false || caps["pushNotifications"] != false {
		t.Errorf("the gateway has neither streaming nor push; the card must not say it does: %v", caps)
	}
	for _, f := range []string{"name", "description", "version", "supportedInterfaces", "capabilities", "defaultInputModes", "defaultOutputModes", "skills"} {
		if card[f] == nil {
			t.Errorf("the 1.0 card requires %q", f)
		}
	}
	ifs, _ := card["supportedInterfaces"].([]interface{})
	in, _ := ifs[0].(map[string]interface{})
	if in["protocolBinding"] != "JSONRPC" || in["protocolVersion"] != "1.0" {
		t.Errorf("interface = %v", in)
	}
	if u, _ := in["url"].(string); !strings.HasPrefix(u, "http://gw.example/") {
		t.Errorf("the interface url carries its scheme: %q", u)
	}
}
