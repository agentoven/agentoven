# Retrieval benchmarks: the AgentOven Pro retrieval engine, compared on the same data

The same two datasets, the same embedding model and the same protocol as in [README.md](README.md), run through the
retrieval engine that ships with AgentOven Pro and through a baseline that reproduces what the community pipeline does
(512-character windows, dense search). The engine's harness is not part of this repository, so these runs cannot be
reproduced from it; the numbers are published so that they can be checked against a Pro installation.

Each cell is the mean over the questions, with a 95% interval in brackets.

## SciFact (300 questions)

| Pipeline | nDCG@10 | recall@10 | MRR | hit@10 |
|---|---|---|---|---|
| baseline: 512-character windows, dense | 0.684 [0.631, 0.737] | 0.787 [0.735, 0.840] | 0.661 | 0.800 |
| engine: 96-token chunks, dense | 0.682 [0.629, 0.734] | 0.787 [0.734, 0.839] | 0.658 | 0.800 |
| engine: hybrid (dense + BM25, rank fusion) | 0.693 [0.645, 0.742] | 0.816 [0.770, 0.862] | 0.665 | 0.837 |
| engine: hybrid + neighbouring chunks + MMR | 0.698 [0.650, 0.746] | 0.816 [0.770, 0.862] | 0.670 | 0.837 |

## NFCorpus (323 questions)

| Pipeline | nDCG@10 | recall@10 | MRR | hit@10 |
|---|---|---|---|---|
| baseline: 512-character windows, dense | 0.304 [0.270, 0.337] | 0.149 [0.122, 0.176] | 0.555 | 0.703 |
| engine: 96-token chunks, dense | 0.300 [0.266, 0.333] | 0.148 [0.121, 0.175] | 0.541 | 0.690 |
| engine: hybrid | 0.303 [0.270, 0.337] | 0.157 [0.128, 0.185] | 0.538 | 0.715 |
| engine: hybrid + neighbouring chunks + MMR | 0.313 [0.279, 0.348] | 0.156 [0.128, 0.185] | 0.545 | 0.715 |

## Reading it

- **On these two datasets the engine is not distinguishable from the baseline.** Every interval overlaps the baseline's.
  Hybrid search raises recall@10 and hit@10 a little on both (SciFact 0.787 to 0.816, NFCorpus 0.149 to 0.157), which is the
  direction expected from adding a lexical leg, but the differences are inside the intervals.
- **Why:** each document is one abstract or one article of a few hundred words. The engine's design (structure-aware chunks,
  tables kept whole, neighbour expansion) is aimed at long documents with tables, where its own evaluation on a synthetic
  long-document set showed a large gain in evidence recall. These datasets do not test that.
- **What is missing to claim more:** a reranker (none was run; an 8-billion-parameter local model as reranker is not a fair
  stand-in for a hosted cross-encoder), long-document and table datasets, and answer-level evaluation.
