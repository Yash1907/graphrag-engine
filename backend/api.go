package main

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// APIServer exposes REST endpoints for the Next.js dashboard and operational health checks.
type APIServer struct {
	store      GraphStore
	ingester   *Ingester
	logger     *log.Logger
	corsOrigin string
}

// NewAPIServer creates an HTTP handler bundle backed by the dual-database store.
func NewAPIServer(store GraphStore, ingester *Ingester, corsOrigin string, logger *log.Logger) *APIServer {
	if corsOrigin == "" {
		corsOrigin = "*"
	}
	if logger == nil {
		logger = log.Default()
	}
	return &APIServer{
		store:      store,
		ingester:   ingester,
		corsOrigin: corsOrigin,
		logger:     logger,
	}
}

// Handler wires routes and cross-cutting middleware (recovery, logging, CORS).
func (s *APIServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/graph", s.handleGraph)
	mux.HandleFunc("/search", s.handleSearch)
	mux.HandleFunc("/retrieve", s.handleRetrieve)
	mux.HandleFunc("/ingest", s.handleIngest)

	return s.withCORS(s.withLogging(s.withRecovery(mux)))
}

func (s *APIServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	status := s.store.Ping(r.Context())
	code := http.StatusOK
	if status.Status != "ok" {
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, status)
}

// handleGraph returns all Neo4j entity nodes and relationships formatted for react-force-graph-2d.
func (s *APIServer) handleGraph(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	graph, err := s.store.FetchGraph(r.Context())
	if err != nil {
		s.logger.Printf("[api] fetch graph error: %v", err)
		writeError(w, http.StatusInternalServerError, "failed to query knowledge graph")
		return
	}

	writeJSON(w, http.StatusOK, graph)
}

// handleSearch queries Elasticsearch 8.x for raw text chunks matching `q`.
func (s *APIServer) handleSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	q := strings.TrimSpace(r.URL.Query().Get("q"))
	limit := 10
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		if parsed, err := strconv.Atoi(rawLimit); err == nil && parsed > 0 {
			limit = parsed
		}
	}

	hits, err := s.store.SearchChunks(r.Context(), q, limit)
	if err != nil {
		s.logger.Printf("[api] elasticsearch query error: %v", err)
		writeError(w, http.StatusBadGateway, "failed to search chunk index")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"query": q,
		"hits":  hits,
	})
}

// handleRetrieve runs hybrid GraphRAG retrieval: Elasticsearch BM25 + multi-hop Neo4j traversal.
func (s *APIServer) handleRetrieve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeError(w, http.StatusBadRequest, "q query parameter is required")
		return
	}

	limit := 2
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		if parsed, err := strconv.Atoi(rawLimit); err == nil && parsed > 0 {
			limit = parsed
		}
	}

	hops := 2
	if rawHops := r.URL.Query().Get("hops"); rawHops != "" {
		if parsed, err := strconv.Atoi(rawHops); err == nil && parsed > 0 {
			hops = parsed
		}
	}

	res, err := s.store.RetrieveHybrid(r.Context(), q, limit, hops)
	if err != nil {
		s.logger.Printf("[api] hybrid retrieval error: %v", err)
		writeError(w, http.StatusBadGateway, "failed to execute hybrid GraphRAG retrieval")
		return
	}

	writeJSON(w, http.StatusOK, res)
}

type ingestRequest struct {
	Source string `json:"source"`
	Text   string `json:"text"`
}

// handleIngest triggers on-demand chunking, Ollama extraction, and dual-store persistence.
func (s *APIServer) handleIngest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.ingester == nil {
		writeError(w, http.StatusServiceUnavailable, "ingestion pipeline not configured")
		return
	}

	var req ingestRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	if strings.TrimSpace(req.Text) == "" {
		writeError(w, http.StatusBadRequest, "text field is required")
		return
	}

	summary, err := s.ingester.IngestRawText(r.Context(), req.Source, req.Text)
	if err != nil {
		s.logger.Printf("[api] on-demand ingest error: %v", err)
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":   err.Error(),
			"summary": summary,
		})
		return
	}

	writeJSON(w, http.StatusOK, summary)
}

func (s *APIServer) withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", s.corsOrigin)
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *APIServer) withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		s.logger.Printf("[http] %s %s (%s)", r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
	})
}

func (s *APIServer) withRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Printf("[panic] recovered in HTTP handler: %v", rec)
				writeError(w, http.StatusInternalServerError, "internal server error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
