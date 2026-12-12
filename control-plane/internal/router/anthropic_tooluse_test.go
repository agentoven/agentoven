package router

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// A tool call whose arguments are empty or do not parse must still be sent
// back to Anthropic with an "input" object, or the next request is refused.
func TestAnthropicToolUseAlwaysCarriesInput(t *testing.T) {
	call := func(id, args string) models.ToolCallResult {
		var tc models.ToolCallResult
		tc.ID, tc.Type = id, "function"
		tc.Function.Name, tc.Function.Arguments = "list_all_product_types", args
		return tc
	}
	msgs := []models.ChatMessage{
		{Role: "user", Content: "hi"},
		{Role: "assistant", ToolCalls: []models.ToolCallResult{call("a", ""), call("b", "{}"), call("c", "{not json"), call("d", `{"x":1}`)}},
		{Role: "tool", ToolCallID: "a", Content: "ok"},
		{Role: "tool", ToolCallID: "b", Content: "ok"},
		{Role: "tool", ToolCallID: "c", Content: "ok"},
		{Role: "tool", ToolCallID: "d", Content: "ok"},
	}
	out, err := (&ModelRouter{}).anthropicMessagesFrom(context.Background(), &models.ModelProvider{}, "claude-haiku-5-5", msgs, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var wire []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	uses := 0
	for _, m := range wire {
		var blocks []json.RawMessage
		if json.Unmarshal(m.Content, &blocks) != nil {
			continue // plain-text content, no blocks
		}
		for _, b := range blocks {
			var block map[string]any
			_ = json.Unmarshal(b, &block)
			switch block["type"] {
			case "tool_use":
				uses++
				if _, ok := block["input"].(map[string]any); !ok {
					t.Errorf("tool_use %v has no input object: %s", block["id"], b)
				}
			default:
				if _, ok := block["input"]; ok {
					t.Errorf("a %v block must not carry input: %s", block["type"], b)
				}
			}
		}
	}
	if uses != 4 {
		t.Fatalf("want 4 tool_use blocks, got %d: %s", uses, raw)
	}
	if !strings.Contains(string(raw), `"input":{"x":1}`) {
		t.Fatalf("arguments that parse must be kept: %s", raw)
	}
}
