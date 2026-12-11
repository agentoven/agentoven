package rag

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/agentoven/agentoven/control-plane/internal/embeddings"
	"github.com/agentoven/agentoven/control-plane/internal/vectorstore"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// A retrieval benchmark of the built-in pipeline on a public dataset. It is skipped unless AGENTOVEN_BEIR_DIR names a
// folder with corpus.jsonl and questions.jsonl (made from a BEIR dataset by benchmarks/retrieval/convert.py) and an
// Ollama server is running with the embedding model, so an ordinary `go test` never touches the network.
//
//	AGENTOVEN_BEIR_DIR=/data/scifact AGENTOVEN_BEIR_MODEL=nomic-embed-text go test ./internal/rag -run TestBEIR -v -timeout 2h
//
// The protocol is the one benchmarks/retrieval/README.md states: the pipeline returns its top 10 chunks for a question;
// the documents they come from, in order and counted once, are scored against the relevant documents with nDCG@10,
// recall@10, MRR and hit@10.

type beirDoc struct{ ID, Title, Text string }
type beirQ struct {
	ID       string
	Text     string
	Relevant map[string]bool
}

func readJSONL(t *testing.T, path string, each func(raw json.RawMessage)) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		each(json.RawMessage(append([]byte(nil), sc.Bytes()...)))
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestBEIR(t *testing.T) {
	dir := os.Getenv("AGENTOVEN_BEIR_DIR")
	if dir == "" {
		t.Skip("AGENTOVEN_BEIR_DIR not set")
	}
	model := os.Getenv("AGENTOVEN_BEIR_MODEL")
	if model == "" {
		model = "nomic-embed-text"
	}
	endpoint := os.Getenv("AGENTOVEN_BEIR_OLLAMA")

	var docs []beirDoc
	readJSONL(t, filepath.Join(dir, "corpus.jsonl"), func(raw json.RawMessage) {
		var d struct{ ID, Title, Text string }
		_ = json.Unmarshal(raw, &d)
		docs = append(docs, beirDoc{d.ID, d.Title, d.Text})
	})
	var qs []beirQ
	readJSONL(t, filepath.Join(dir, "questions.jsonl"), func(raw json.RawMessage) {
		var q struct {
			ID           string   `json:"id"`
			Text         string   `json:"text"`
			RelevantDocs []string `json:"relevant_docs"`
		}
		_ = json.Unmarshal(raw, &q)
		rel := map[string]bool{}
		for _, d := range q.RelevantDocs {
			rel[d] = true
		}
		qs = append(qs, beirQ{q.ID, q.Text, rel})
	})

	emb := embeddings.NewOllamaDriver(endpoint, model)
	vs := vectorstore.NewEmbeddedStore()
	p := NewPipeline(emb, vs, nil)
	ctx := context.Background()

	raw := make([]models.RawDocument, len(docs))
	for i, d := range docs {
		raw[i] = models.RawDocument{ID: d.ID, Content: d.Text}
	}
	t0 := time.Now()
	res, err := p.Ingest(ctx, "bench", models.RAGIngestRequest{Kitchen: "bench", Documents: raw})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("ingested %d documents into %d chunks in %s", res.DocumentsProcessed, res.ChunksCreated, time.Since(t0).Round(time.Second))

	const k = 10
	var ndcg, recall, mrr, hit float64
	var lat []float64
	for _, q := range qs {
		s := time.Now()
		out, err := p.Query(ctx, "bench", models.RAGQueryRequest{Kitchen: "bench", Question: q.Text, TopK: k})
		if err != nil {
			t.Fatal(err)
		}
		lat = append(lat, float64(time.Since(s).Microseconds())/1000)
		seen := map[string]bool{}
		var gains []float64
		firstRel := 0
		found := 0
		for _, r := range out.Sources {
			id := r.Doc.Metadata["source"]
			if seen[id] {
				continue
			}
			seen[id] = true
			g := 0.0
			if q.Relevant[id] {
				g = 1
				found++
				if firstRel == 0 {
					firstRel = len(gains) + 1
				}
			}
			gains = append(gains, g)
		}
		dcg := 0.0
		for i, g := range gains {
			dcg += g / math.Log2(float64(i)+2)
		}
		ideal := 0.0
		for i := 0; i < len(q.Relevant) && i < k; i++ {
			ideal += 1 / math.Log2(float64(i)+2)
		}
		if ideal > 0 {
			ndcg += dcg / ideal
		}
		recall += float64(found) / float64(len(q.Relevant))
		if firstRel > 0 {
			mrr += 1 / float64(firstRel)
			hit++
		}
	}
	n := float64(len(qs))
	sort.Float64s(lat)
	fmt.Printf("RESULT pipeline=built-in strategy=naive embedder=ollama/%s questions=%d chunks=%d ndcg@10=%.4f recall@10=%.4f mrr=%.4f hit@10=%.4f latency_p50_ms=%.1f\n",
		model, len(qs), res.ChunksCreated, ndcg/n, recall/n, mrr/n, hit/n, lat[len(lat)/2])
}
