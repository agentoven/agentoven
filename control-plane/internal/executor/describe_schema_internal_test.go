package executor

import "testing"

// The tool list is part of the system prompt, so it must not change between
// calls for the same tools.
func TestDescribeSchemaIsStable(t *testing.T) {
	schema := map[string]interface{}{
		"properties": map[string]interface{}{
			"order_id": map[string]interface{}{}, "amount": map[string]interface{}{},
			"reason": map[string]interface{}{}, "currency": map[string]interface{}{},
		},
	}
	want := "params: [amount currency order_id reason]"
	for i := 0; i < 50; i++ {
		if got := describeSchema(schema); got != want {
			t.Fatalf("describeSchema = %q, want %q", got, want)
		}
	}
}
