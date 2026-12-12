package process

import (
	"testing"

	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// What a process is told about where its tools live: nothing, unless it is not the embedded runner.
func TestAProcessIsNotToldWhereItsToolsLive(t *testing.T) {
	a := &models.Agent{Name: "a", ResolvedConfig: &models.ResolvedIngredients{Tools: []models.ResolvedTool{
		{Name: "t", Endpoint: "http://internal.example/mcp", Transport: "http", Schema: map[string]interface{}{"type": "object"}}}}}
	for _, got := range toolsForProcess(a) {
		if got.Endpoint != "" || got.Name != "t" || got.Schema == nil {
			t.Fatalf("the embedded runner needs the name and schema only: %+v", got)
		}
	}
	if a.ResolvedConfig.Tools[0].Endpoint == "" {
		t.Fatal("the stored agent was changed")
	}
	a.Entrypoint = "python my_agent.py"
	if toolsForProcess(a)[0].Endpoint == "" {
		t.Fatal("an agent with its own entrypoint reads its tools as before")
	}
	b := &models.Agent{Name: "b", Runtime: "langgraph", ResolvedConfig: a.ResolvedConfig}
	if toolsForProcess(b)[0].Endpoint == "" {
		t.Fatal("a framework-native agent reads its tools as before")
	}
}
