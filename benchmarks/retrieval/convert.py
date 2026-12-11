#!/usr/bin/env python3
"""Convert a BEIR dataset (corpus.jsonl, queries.jsonl, qrels/test.tsv) to the corpus and question files kneval reads.

    python3 convert.py <beir-dir> <out-dir>

The questions are the test queries that have at least one relevant document (score > 0). A document's text is its
title and body, as BEIR's own evaluation embeds it. Nothing is downloaded here: get the dataset from
https://github.com/beir-cellar/beir (the zip files it lists) and unzip it first.
"""
import csv, json, os, sys

src, out = sys.argv[1], sys.argv[2]
os.makedirs(out, exist_ok=True)

n_docs = 0
with open(os.path.join(src, "corpus.jsonl")) as f, open(os.path.join(out, "corpus.jsonl"), "w") as w:
    for line in f:
        d = json.loads(line)
        text = ((d.get("title") or "").strip() + "\n\n" + (d.get("text") or "").strip()).strip()
        w.write(json.dumps({"id": d["_id"], "title": d.get("title", ""), "text": text}) + "\n")
        n_docs += 1

queries = {}
with open(os.path.join(src, "queries.jsonl")) as f:
    for line in f:
        q = json.loads(line)
        queries[q["_id"]] = q["text"]

rel = {}
with open(os.path.join(src, "qrels", "test.tsv")) as f:
    for row in csv.reader(f, delimiter="\t"):
        if row[0] == "query-id":
            continue
        if int(row[2]) > 0:
            rel.setdefault(row[0], []).append(row[1])

n_q = 0
with open(os.path.join(out, "questions.jsonl"), "w") as w:
    for qid, docs in rel.items():
        if qid in queries:
            w.write(json.dumps({"id": qid, "text": queries[qid], "relevant_docs": docs, "type": "factoid"}) + "\n")
            n_q += 1
print(f"{n_docs} documents, {n_q} questions")
