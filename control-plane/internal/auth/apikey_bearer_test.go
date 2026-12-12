package auth

import (
	"context"
	"net/http/httptest"
	"testing"
)

// An unknown bearer token belongs to another provider (OIDC, the model gateway's agent tokens), so the
// env API key provider must pass it on; an unknown X-API-Key is still refused.
func TestUnknownBearerTokensAreLeftToOtherProviders(t *testing.T) {
	t.Setenv("AGENTOVEN_API_KEYS", "the-real-key")
	p := NewAPIKeyProvider()

	r := httptest.NewRequest("GET", "/v1/chat/completions", nil)
	r.Header.Set("Authorization", "Bearer some-gateway-token")
	if id, err := p.Authenticate(context.Background(), r); id != nil || err != nil {
		t.Fatalf("unknown bearer: got %v, %v; want it passed on", id, err)
	}

	r = httptest.NewRequest("GET", "/api/v1/agents", nil)
	r.Header.Set("X-API-Key", "wrong")
	if _, err := p.Authenticate(context.Background(), r); err == nil {
		t.Fatal("a wrong X-API-Key was not refused")
	}

	r = httptest.NewRequest("GET", "/api/v1/agents", nil)
	r.Header.Set("Authorization", "Bearer the-real-key")
	if id, err := p.Authenticate(context.Background(), r); err != nil || id == nil {
		t.Fatalf("the real key as a bearer: %v, %v", id, err)
	}
}
