package catalog

import (
	"testing"

	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// Another provider's copy of a model can be filed under the key "<this provider>/<model>" (deepinfra lists
// "anthropic/claude-haiku-4-5"); Lookup must not return it for the first provider.
func TestLookupDoesNotReturnAnotherProvidersEntryForAProviderQualifiedKey(t *testing.T) {
	c := NewCatalog(t.TempDir())
	own := &models.ModelCapability{ModelID: "claude-haiku-4-5", ProviderKind: "anthropic", ModelName: "claude-haiku-4-5", MaxOutputTokens: 64000}
	other := &models.ModelCapability{ModelID: "deepinfra/anthropic/claude-haiku-4-5", ProviderKind: "deepinfra", ModelName: "anthropic/claude-haiku-4-5", MaxOutputTokens: 200000}
	c.models["claude-haiku-4-5"] = own
	c.models["anthropic/claude-haiku-4-5"] = other // what the later write leaves behind
	if got := c.Lookup("anthropic", "claude-haiku-4-5"); got != own {
		t.Fatalf("got %+v", got)
	}
	if got := c.Lookup("deepinfra", "anthropic/claude-haiku-4-5"); got == nil {
		t.Fatal("the provider's own entry is still found by its own name")
	}
}
