package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/agentoven/agentoven/control-plane/internal/store"
	"github.com/agentoven/agentoven/control-plane/pkg/middleware"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

func promptRouter(h *Handlers) http.Handler {
	r := chi.NewRouter()
	r.Post("/prompts", h.CreatePrompt)
	r.Put("/prompts/{promptName}", h.UpdatePrompt)
	r.Get("/prompts/{promptName}/versions", h.ListPromptVersions)
	r.Post("/prompts/{promptName}/rollback", h.RollbackPrompt)
	return r
}

func promptCall(t *testing.T, r http.Handler, kitchen, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req.WithContext(middleware.SetKitchen(req.Context(), kitchen)))
	return rec
}

func TestPromptRollbackSavesTheOldVersionAsANewOne(t *testing.T) {
	h := &Handlers{Store: store.NewMemoryStore()}
	r := promptRouter(h)

	if rec := promptCall(t, r, "default", "POST", "/prompts", `{"name":"greet","template":"Hello {{name}}\nBe brief.","tags":["a"]}`); rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	if rec := promptCall(t, r, "default", "PUT", "/prompts/greet", `{"template":"Hello {{name}} from {{city}}","tags":["b"]}`); rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}

	if rec := promptCall(t, r, "default", "POST", "/prompts/greet/rollback", `{}`); rec.Code != http.StatusBadRequest {
		t.Errorf("rollback without a version: want 400, got %d", rec.Code)
	}
	if rec := promptCall(t, r, "default", "POST", "/prompts/greet/rollback", `{"version":2}`); rec.Code != http.StatusConflict {
		t.Errorf("rollback to the current version: want 409, got %d", rec.Code)
	}
	if rec := promptCall(t, r, "default", "POST", "/prompts/greet/rollback", `{"version":7}`); rec.Code != http.StatusNotFound {
		t.Errorf("rollback to a missing version: want 404, got %d", rec.Code)
	}
	if rec := promptCall(t, r, "team-b", "POST", "/prompts/greet/rollback", `{"version":1}`); rec.Code != http.StatusNotFound {
		t.Errorf("another kitchen's prompt: want 404, got %d", rec.Code)
	}

	rec := promptCall(t, r, "default", "POST", "/prompts/greet/rollback", `{"version":1}`)
	var rb struct {
		Prompt          models.Prompt `json:"prompt"`
		RestoredVersion int           `json:"restored_version"`
		PreviousVersion int           `json:"previous_version"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &rb) != nil {
		t.Fatalf("rollback: %d %s", rec.Code, rec.Body.String())
	}
	if rb.Prompt.Version != 3 || rb.RestoredVersion != 1 || rb.PreviousVersion != 2 ||
		rb.Prompt.Template != "Hello {{name}}\nBe brief." || strings.Join(rb.Prompt.Tags, ",") != "a" ||
		strings.Join(rb.Prompt.Variables, ",") != "name" {
		t.Fatalf("rollback result: %+v", rb)
	}
	rec = promptCall(t, r, "default", "GET", "/prompts/greet/versions", "")
	var vs []models.Prompt
	if json.Unmarshal(rec.Body.Bytes(), &vs) != nil || len(vs) != 3 {
		t.Fatalf("every version is kept after a rollback: %s", rec.Body.String())
	}
}
