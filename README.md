# EDGE — Entity-Driven Graph Engine (GraphRAG)

**An enterprise-grade Graph Retrieval-Augmented Generation (GraphRAG) monorepo that transforms unstructured documents into a queryable, provenance-backed entity-relationship ontology using local LLMs, a dual-database architecture (Neo4j 5.x + Elasticsearch 8.x), a concurrent Go ingestion/retrieval engine, a Python evaluation harness, and an interactive Next.js force-directed visualization dashboard.**

---

## Architectural Inspiration

Naive vector-similarity RAG pipelines excel at local fact lookup ("chunk A contains keyword X") but break down on **multi-hop relational queries** and **global corpus sensemaking**—for example, tracing how a typhoon shutdown at a tier-1 wafer fab in Hsinchu cascades into buffer depletion risks at an Austin robotics plant via shared SoC dependencies.

This architecture draws directly from two foundational paradigms:

1. **Microsoft Research's GraphRAG** (*"From Local to Global: A Graph RAG Approach to Query-Focused Summarization"*, Edge et al., 2024): Extracting explicit entity-relationship subgraphs from overlapping text chunks so structural topology captures cross-document dependencies that flat dense embeddings miss.
2. **Snorkel AI's Programmatic Ontology & Weak Supervision Principles**: Rather than allowing an LLM to emit unconstrained prose or drifting schemas, `extractor.go` enforces a strict JSON ontology contract (`Company`, `Risk`, `Location`, `Facility`, `Product`, `Regulation`, `Consortium`, `Person`) paired with deterministic canonicalization (`snake_case` entity IDs, `PascalCase` node labels, `UPPER_SNAKE_CASE` edge types) so noisy local LLM outputs converge cleanly into an enterprise-grade knowledge graph.

---

## System Architecture

```mermaid
flowchart LR
    Docs["Unstructured Reports<br/>(data/sample_report.txt)"] --> Ingester["Go Ingester<br/>(Boundary-Aware Chunker)"]
    Ingester --> Pool["Bounded Worker Pool<br/>(Goroutines + Channels)"]
    Pool --> Ollama["Ollama REST API<br/>(Llama 3 8B, JSON Mode)"]
    Ollama --> Norm["Schema Normalizer &<br/>Cypher Sanitizer"]
    Norm -->|"Cypher MERGE<br/>(Entities, Edges, Provenance)"| Neo4j["Neo4j 5.x<br/>(Property Graph Store)"]
    Ingester -->|"Idempotent PUT /_doc<br/>(Raw Text Chunks)"| ES["Elasticsearch 8.x<br/>(BM25 Search Store)"]
    Neo4j --> API["Go REST API<br/>(:8080 /graph, /search, /retrieve, /ingest)"]
    ES --> API
    API --> Proxy["Next.js App Router<br/>(/api/* Proxy Routes)"]
    Proxy --> UI["Dark-Mode Force Graph UI<br/>(react-force-graph-2d)"]
```

### Repository Layout

```text
graphrag-engine/
├── docker-compose.yml          # Neo4j 5.x, Elasticsearch 8.x (security off), Ollama
├── README.md
├── backend/
│   ├── go.mod                  # Go module with neo4j-go-driver/v5
│   ├── main.go                 # CLI flags, env config, graceful HTTP shutdown
│   ├── ingester.go             # Concurrent file reading, overlapping chunker, worker pool
│   ├── extractor.go            # Ollama /api/generate client + strict JSON schema normalizer
│   ├── storage.go              # Neo4j Cypher MERGE & Elasticsearch 8 REST indexing
│   ├── api.go                  # REST server (/graph, /search, /ingest, /health)
│   └── pipeline_test.go        # Unit tests for chunking, normalization, worker pool, & HTTP API
├── data/
│   └── sample_report.txt       # 3-paragraph global semiconductor supply-chain report
├── eval/
│   ├── qa_benchmark.json       # Multi-hop cross-chunk QA evaluation suite
│   ├── benchmark.py            # Python BM25 vs. Hybrid GraphRAG & latency harness
│   └── benchmark_results.json  # Reproducible live benchmark measurements
└── frontend/
    ├── package.json
    ├── tailwind.config.ts
    └── app/
        ├── globals.css
        ├── layout.tsx
        ├── page.tsx            # Dark-mode enterprise dashboard + react-force-graph-2d
        └── api/
            ├── graph/route.ts  # Next.js proxy -> Go GET /graph
            ├── search/route.ts # Next.js proxy -> Go GET /search
            └── ingest/route.ts # Next.js proxy -> Go POST /ingest
```

---

## Key Engineering & Design Decisions

| Component | Design Choice | Rationale |
| :--- | :--- | :--- |
| **Worker Pool & Backpressure** | Fixed goroutine pool reading from a bounded `chan TextChunk` (`workers * 2`) | Prevents file readers from flooding memory while saturating local Ollama inference safely. |
| **Deterministic Chunk IDs** | SHA-256 hash of `(sourceFile, index, text)` | Enables idempotent retries and re-ingestion across both Neo4j and Elasticsearch without duplicate chunks. |
| **Constrained LLM Extraction** | `format: "json"`, `temperature: 0.0`, strict system prompt + Go normalizer | Eliminates markdown/preamble leakage and resolves name-vs-ID mismatches before database writes. |
| **Idempotent Graph Writes** | Neo4j uniqueness constraints on `:Entity(id)` & `:Chunk(id)` + `MERGE` | Safe under concurrent workers; repeated mentions enrich existing nodes and link `:MENTIONED_IN` provenance. |
| **Cypher Injection Defense** | Strict regex sanitization (`[A-Za-z_][A-Za-z0-9_]*`) on labels/rel types + parameterized properties | Cypher does not allow parameterized labels/relationship types; sanitizing identifiers guarantees safety. |
| **Dual-Database Split** | Neo4j for multi-hop topology + Elasticsearch for BM25 chunk retrieval | Keeps graph queries fast on clean `:Entity` nodes while preserving full-text search over raw source paragraphs. |

---

## Getting Started

### Prerequisites

- **Docker & Docker Compose**
- **Go 1.23+**
- **Node.js 20+** and **npm**

### 1. Start Infrastructure Services (Neo4j, Elasticsearch, Ollama)

From the repository root:

```bash
docker compose up -d
```

Verify all three containers are healthy:

```bash
docker compose ps
```

Exposed local endpoints:
- **Neo4j Browser / Bolt**: `http://localhost:7474` / `bolt://localhost:7687` (credentials: `neo4j` / `graphrag_password`)
- **Elasticsearch 8.x**: `http://localhost:9200` (single-node, security disabled for local development)
- **Ollama API**: `http://localhost:11434`

### 2. Pull the Llama 3 8B Model in Ollama

Pull `llama3` inside the running Ollama container (first-time download is ~4.7 GB):

```bash
docker exec -it graphrag-ollama ollama pull llama3
```

Confirm the model is available:

```bash
docker exec -it graphrag-ollama ollama list
```

### 3. Run the Go Backend (Ingest + REST API)

Run the backend against the included 3-paragraph supply-chain intelligence report (`data/sample_report.txt`). This will concurrently chunk the file, extract entities and relationships via Llama 3, persist the ontology to Neo4j + Elasticsearch, and start the HTTP server on `:8080`:

```bash
cd backend
go mod tidy
go run . -ingest ../data/sample_report.txt -workers 2
```

> **Hardware Tip:** On GPU-accelerated hosts, `-workers 4` saturates Ollama effectively. On CPU-only Docker environments, `-workers 2` pairs well with the `10m` extraction timeout and `num_predict: 768` token cap in `extractor.go`.

To start the API server without re-ingesting on startup:

```bash
cd backend
go run .
```

To run the Go unit tests (no external databases required):

```bash
cd backend
go test -v ./...
```

### 4. Start the Next.js Frontend Dashboard

In a new terminal:

```bash
cd frontend
npm install
npm run dev
```

Open **[http://localhost:3000](http://localhost:3000)** in your browser.

> **Offline Preview Tip:** If you open the dashboard before pulling `llama3` or starting the Go backend, the UI offers a one-click **"Load Supply-Chain Preview"** button so you can still inspect the force-directed ontology UX immediately.

### Verified End-to-End Sample Run & Benchmarks

Ingesting `data/sample_report.txt` against containerized **Ollama (`llama3`)**, **Neo4j 5.26**, and **Elasticsearch 8.17** and running `python eval/benchmark.py` produced:

- **Ingestion & Entity Deduplication:** `3/3` overlapping chunks committed; `37` extracted mentions resolved via Cypher `MERGE` into **`29` unique `:Entity` nodes** (**21.6% deduplication**) and **`24` directed edges** across `8` ontology labels (`10` Company, `12` Location, `2` Facility, `1` Consortium, `1` Person, `1` Product, `1` Regulation, `1` Risk).
- **Multi-Hop Retrieval Benchmark (`8` cross-chunk QA queries, `chunk_limit=1`, `hops=2`):**

| Retrieval Strategy | Mean Entity Recall | Full-Question Pass Rate |
| :--- | :---: | :---: |
| **Elasticsearch BM25 Only** (`/search`) | `75.0%` | `25.0%` (`2/8`) |
| **EDGE Hybrid GraphRAG** (`/retrieve`: BM25 + 2-Hop Neo4j) | **`100.0%`** (**+25 pp**) | **`100.0%`** (`8/8`, **4x**) |

- **Query Latency (`100` requests/endpoint against live Dockerized Neo4j + Elasticsearch):**

| Endpoint | p50 Latency | p95 Latency |
| :--- | :---: | :---: |
| `GET /search` (Elasticsearch BM25) | `12.35 ms` | `27.93 ms` |
| `GET /graph` (Full Neo4j Ontology) | `19.67 ms` | `32.38 ms` |
| `GET /retrieve` (Hybrid BM25 + 2-Hop Cypher) | `23.17 ms` | `46.46 ms` |

Reproduce anytime with the stack running:

```bash
python eval/benchmark.py
```

---

## REST API Reference

| Method | Endpoint | Description |
| :--- | :--- | :--- |
| `GET` | `/graph` | Queries Neo4j for all `:Entity` nodes and entity-to-entity relationships formatted as `{ nodes, links, stats }` for `react-force-graph-2d`. |
| `GET` | `/search?q=...&limit=10` | Executes a BM25 `multi_match` query against Elasticsearch `graphrag_chunks` and returns matching provenance text chunks. |
| `GET` | `/retrieve?q=...&limit=2&hops=2` | Executes hybrid GraphRAG retrieval: Elasticsearch BM25 seed chunks + bounded `1..N`-hop Neo4j Cypher traversal over `:Entity` relationships. |
| `POST` | `/ingest` | Accepts `{"source": "name.txt", "text": "..."}` to chunk, extract via Llama 3, and merge into Neo4j + Elasticsearch on demand. |
| `GET` | `/health` | Verifies live connectivity to both Neo4j and Elasticsearch. |

### Configuration Environment Variables

| Variable | Default | Description |
| :--- | :--- | :--- |
| `NEO4J_URI` | `bolt://localhost:7687` | Neo4j Bolt connection URI |
| `NEO4J_USER` | `neo4j` | Neo4j username |
| `NEO4J_PASSWORD` | `graphrag_password` | Neo4j password |
| `ELASTICSEARCH_URL` | `http://localhost:9200` | Elasticsearch REST base URL |
| `ELASTICSEARCH_INDEX` | `graphrag_chunks` | Elasticsearch index for raw chunks |
| `OLLAMA_URL` | `http://localhost:11434/api/generate` | Ollama generation endpoint |
| `OLLAMA_MODEL` | `llama3` | Ollama model tag |
| `API_ADDR` | `:8080` | Go HTTP server listen address |
| `WORKERS` | `4` | Concurrent extraction worker pool size |
| `BACKEND_URL` | `http://localhost:8080` | Used by Next.js `/api/*` proxy routes |
