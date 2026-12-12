package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ragpkg "github.com/agentoven/agentoven/control-plane/internal/rag"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

type stubRAG struct{ queried bool }

func (s *stubRAG) Name() string { return "stub" }
func (s *stubRAG) Query(context.Context, string, models.RAGQueryRequest) (*models.RAGQueryResult, error) {
	s.queried = true
	return &models.RAGQueryResult{}, nil
}
func (s *stubRAG) Ingest(context.Context, string, models.RAGIngestRequest) (*models.RAGIngestResult, error) {
	return &models.RAGIngestResult{}, nil
}
func (s *stubRAG) Strategies() []models.RAGStrategy  { return []models.RAGStrategy{models.RAGNaive} }
func (s *stubRAG) HealthCheck(context.Context) error { return nil }

func TestAnUnknownRAGStrategyIs400AndNamesTheValidOnes(t *testing.T) {
	reg := ragpkg.NewRegistry()
	svc := &stubRAG{}
	reg.Register("built-in", svc)
	h := &RAGHandlers{RAGRegistry: reg}

	rec := httptest.NewRecorder()
	h.RAGQuery(rec, httptest.NewRequest(http.MethodPost, "/api/v1/rag/query", strings.NewReader(`{"question":"q","strategy":"made_up"}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "naive") || svc.queried {
		t.Fatalf("unknown strategy: want 400 listing the valid ones and no query; got %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.RAGQuery(rec, httptest.NewRequest(http.MethodPost, "/api/v1/rag/query", strings.NewReader(`{"question":"q","strategy":"naive"}`)))
	if rec.Code != http.StatusOK || !svc.queried {
		t.Fatalf("a valid strategy runs: %d %s", rec.Code, rec.Body.String())
	}
}
