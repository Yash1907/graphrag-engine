"""Reproducible Retrieval Accuracy & Query Latency Benchmark for EDGE (GraphRAG Engine).

Compares:
  1. Baseline Lexical RAG: Elasticsearch BM25 top-k chunk retrieval (/search)
  2. EDGE Hybrid GraphRAG: Elasticsearch BM25 + bounded 2-hop Neo4j Cypher traversal (/retrieve)

Also benchmarks p50/p95 query latency across /graph, /search, and /retrieve.
"""

from __future__ import annotations

import json
import statistics
import time
import urllib.parse
import urllib.request
from pathlib import Path

API_BASE = "http://localhost:8080"
BENCH_FILE = Path(__file__).with_name("qa_benchmark.json")
RESULTS_FILE = Path(__file__).with_name("benchmark_results.json")


def get_json(path: str) -> tuple[dict, float]:
    t0 = time.perf_counter()
    with urllib.request.urlopen(f"{API_BASE}{path}", timeout=15) as resp:
        data = json.loads(resp.read().decode("utf-8"))
    elapsed_ms = (time.perf_counter() - t0) * 1000.0
    return data, elapsed_ms


def normalize(text: str) -> str:
    return " ".join(text.lower().replace(".", "").split())


def entity_present_in_text(entity: str, corpus_text: str) -> bool:
    norm_ent = normalize(entity)
    norm_corpus = normalize(corpus_text)
    if norm_ent in norm_corpus:
        return True
    # Match core token stem (e.g., "Aethelgard Semiconductor" for "Aethelgard Semiconductor Corp.")
    tokens = [t for t in norm_ent.split() if t not in {"corp", "inc", "ltd", "co", "gmbh"}]
    return bool(tokens) and " ".join(tokens) in norm_corpus


def evaluate_retrieval(chunk_limit: int = 1, hops: int = 2) -> dict:
    cases = json.loads(BENCH_FILE.read_text(encoding="utf-8"))

    bm25_recalls = []
    edge_recalls = []
    bm25_full_pass = 0
    edge_full_pass = 0
    per_case = []

    for case in cases:
        q = case["query"]
        targets = case["target_entities"]
        encoded_q = urllib.parse.quote(q)

        # 1. BM25-Only Top-K Baseline
        bm25_resp, _ = get_json(f"/search?q={encoded_q}&limit={chunk_limit}")
        bm25_text = " ".join(h.get("text", "") for h in bm25_resp.get("hits", []))
        bm25_hits = [t for t in targets if entity_present_in_text(t, bm25_text)]
        bm25_recall = len(bm25_hits) / len(targets)
        bm25_recalls.append(bm25_recall)
        if len(bm25_hits) == len(targets):
            bm25_full_pass += 1

        # 2. EDGE Hybrid GraphRAG (BM25 + 2-Hop Neo4j Traversal)
        edge_resp, _ = get_json(f"/retrieve?q={encoded_q}&limit={chunk_limit}&hops={hops}")
        edge_corpus = " ".join(
            [h.get("text", "") for h in edge_resp.get("chunks", [])]
            + [n.get("name", "") for n in edge_resp.get("nodes", [])]
            + [l.get("description", "") for l in edge_resp.get("links", [])]
        )
        edge_hits = [t for t in targets if entity_present_in_text(t, edge_corpus)]
        edge_recall = len(edge_hits) / len(targets)
        edge_recalls.append(edge_recall)
        if len(edge_hits) == len(targets):
            edge_full_pass += 1

        per_case.append({
            "id": case["id"],
            "bm25_recall": round(bm25_recall, 3),
            "edge_recall": round(edge_recall, 3),
            "bm25_found": len(bm25_hits),
            "edge_found": len(edge_hits),
            "targets": len(targets),
            "edge_subgraph_nodes": len(edge_resp.get("nodes", [])),
            "edge_subgraph_links": len(edge_resp.get("links", [])),
        })

    n = len(cases)
    return {
        "queries": n,
        "chunk_limit": chunk_limit,
        "hops": hops,
        "bm25_mean_entity_recall": round(statistics.mean(bm25_recalls), 4),
        "edge_mean_entity_recall": round(statistics.mean(edge_recalls), 4),
        "bm25_full_question_pass_rate": round(bm25_full_pass / n, 4),
        "edge_full_question_pass_rate": round(edge_full_pass / n, 4),
        "cases": per_case,
    }


def percentile(sorted_vals: list[float], pct: float) -> float:
    idx = min(len(sorted_vals) - 1, max(0, int(round((pct / 100.0) * (len(sorted_vals) - 1)))))
    return sorted_vals[idx]


def benchmark_latency(iterations: int = 100) -> dict:
    endpoints = {
        "graph": "/graph",
        "search_bm25": "/search?q=Aethelgard&limit=2",
        "retrieve_hybrid_2hop": "/retrieve?q=Selenite%20Mining%20Consortium&limit=1&hops=2",
    }
    # Warm-up pass
    for path in endpoints.values():
        get_json(path)

    stats = {}
    for name, path in endpoints.items():
        latencies = []
        for _ in range(iterations):
            _, ms = get_json(path)
            latencies.append(ms)
        latencies.sort()
        stats[name] = {
            "iterations": iterations,
            "mean_ms": round(statistics.mean(latencies), 2),
            "p50_ms": round(percentile(latencies, 50), 2),
            "p95_ms": round(percentile(latencies, 95), 2),
            "max_ms": round(max(latencies), 2),
        }
    return stats


def main() -> None:
    health, _ = get_json("/health")
    graph, _ = get_json("/graph")
    retrieval = evaluate_retrieval(chunk_limit=1, hops=2)
    latency = benchmark_latency(iterations=100)

    report = {
        "health": health,
        "graph_stats": graph.get("stats", {}),
        "retrieval_benchmark": retrieval,
        "latency_benchmark": latency,
    }
    RESULTS_FILE.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    print(json.dumps(report, indent=2))


if __name__ == "__main__":
    main()
