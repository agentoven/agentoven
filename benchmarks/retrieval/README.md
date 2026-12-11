# Retrieval benchmarks

How well the built-in retrieval pipeline finds the right documents on public datasets, with a real embedding model.
Everything here can be re-run. The numbers are for the code at the commit named below, on one machine, and are not a
claim about any other corpus.

## Protocol

- **Datasets:** two BEIR datasets (Thakur et al., 2021, <https://github.com/beir-cellar/beir>), test split, queries with
  at least one relevant document.

  | Dataset | Documents | Questions | Content |
  |---|---|---|---|
  | SciFact | 5,183 | 300 | claims, answered by a scientific abstract |
  | NFCorpus | 3,633 | 323 | nutrition questions, answered by medical articles |

- **Embedding model:** `nomic-embed-text` (768 dimensions) served by Ollama 0.40.3, the model the pipeline's Ollama
  driver names for local use. The built-in pipeline sends no query prefix; that is how it ships.
- **What is measured:** the pipeline returns its top 10 chunks for a question. The documents those chunks come from, in
  order and counted once, are scored against the relevant documents. nDCG@10 and recall@10 are on documents; MRR is the
  reciprocal rank of the first relevant document; hit@10 is the share of questions with at least one relevant document.
  This is **not** the usual BEIR protocol, which ranks whole documents; here a document needs a chunk in the top 10, so
  recall@10 is lower than a document-ranking system would report, and the numbers are not comparable with published BEIR
  tables.
- **Machine:** Apple M5 Max, 36 GB. Latency is the time of one query against an in-memory index, embedding included;
  it says nothing about a database-backed deployment.

## Results: the built-in pipeline

Commit `e3d03ab`, strategy `naive` (embed the question, search, return the nearest chunks), the in-memory vector store,
the default chunker.

| Dataset | Chunks | nDCG@10 | recall@10 | MRR | hit@10 | p50 latency |
|---|---|---|---|---|---|---|
| SciFact | 10,327 | 0.676 | 0.784 | 0.650 | 0.800 | 22 ms |
| NFCorpus | 7,211 | 0.313 | 0.150 | 0.542 | 0.715 | 21 ms |

The other strategies of the pipeline (`sentence-window`, `parent-document`, `hyde`, `agentic`) were not run: the last two
call a language model, and the first two change what is returned around a chunk, not which document is found.

## Reproduce

```bash
# 1. a dataset, unzipped (BEIR lists the links; for example SciFact)
curl -LO https://public.ukp.informatik.tu-darmstadt.de/thakur/BEIR/datasets/scifact.zip && unzip scifact.zip

# 2. the files the test reads
python3 benchmarks/retrieval/convert.py scifact /tmp/scifact

# 3. an Ollama server with the model
ollama pull nomic-embed-text

# 4. the test (skipped unless AGENTOVEN_BEIR_DIR is set)
cd control-plane
AGENTOVEN_BEIR_DIR=/tmp/scifact go test ./internal/rag -run TestBEIR -v -timeout 2h
```

It prints one `RESULT` line with the metrics. `AGENTOVEN_BEIR_MODEL` and `AGENTOVEN_BEIR_OLLAMA` name another model
or server.

## What these numbers do not show

- Two datasets, one embedding model, one machine, one run. The intervals of the engine comparison in
  [pro-engine.md](pro-engine.md) show how much of a difference is noise.
- Both datasets are scientific and medical text in English. Nothing here measures tables, scanned documents, code,
  other languages or access-controlled corpora.
- No language model reads the retrieved text, so answer quality, citations and refusal are not measured.
