package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	logger := log.New(os.Stdout, "[graphrag] ", log.LstdFlags|log.Lmsgprefix)

	var (
		ingestPath = flag.String("ingest", envOrDefault("INGEST_FILE", ""), "Optional comma-separated file path(s) to ingest on startup")
		ingestOnly = flag.Bool("ingest-only", false, "Exit immediately after completing startup ingestion")
		apiAddr    = flag.String("addr", envOrDefault("API_ADDR", ":8080"), "HTTP listen address")
		workers    = flag.Int("workers", envOrInt("WORKERS", 4), "Number of concurrent extraction workers")
		chunkSize  = flag.Int("chunk-size", envOrInt("CHUNK_SIZE", 900), "Target chunk size in characters")
		overlap    = flag.Int("overlap", envOrInt("CHUNK_OVERLAP", 120), "Overlap between adjacent chunks")
	)
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	store, err := NewDualStore(
		envOrDefault("NEO4J_URI", "bolt://localhost:7687"),
		envOrDefault("NEO4J_USER", "neo4j"),
		envOrDefault("NEO4J_PASSWORD", "graphrag_password"),
		envOrDefault("NEO4J_DB", "neo4j"),
		envOrDefault("ELASTICSEARCH_URL", "http://localhost:9200"),
		envOrDefault("ELASTICSEARCH_INDEX", "graphrag_chunks"),
	)
	if err != nil {
		logger.Fatalf("failed to initialize storage layer: %v", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := store.Close(shutdownCtx); err != nil {
			logger.Printf("error closing storage driver: %v", err)
		}
	}()

	// Retry schema initialization briefly to tolerate databases still warming up via Docker Compose.
	if err := ensureSchemaWithRetry(ctx, store, logger, 5); err != nil {
		logger.Fatalf("schema initialization failed (are Neo4j and Elasticsearch running?): %v", err)
	}
	logger.Println("Neo4j constraints and Elasticsearch index mapping verified")

	extractor := NewOllamaExtractor(
		envOrDefault("OLLAMA_URL", "http://localhost:11434/api/generate"),
		envOrDefault("OLLAMA_MODEL", "llama3"),
	)

	ingester := NewIngester(
		IngestConfig{
			Workers:      *workers,
			ChunkSize:    *chunkSize,
			ChunkOverlap: *overlap,
		},
		extractor,
		store,
		logger,
	)

	if strings.TrimSpace(*ingestPath) != "" {
		paths := splitPaths(*ingestPath)
		logger.Printf("starting concurrent ingestion for %d file(s) with %d workers", len(paths), *workers)
		summary, err := ingester.IngestFiles(ctx, paths)
		if err != nil {
			logger.Fatalf("startup ingestion failed: %v", err)
		}
		logger.Printf("ingestion complete in %s: %d/%d chunks succeeded, %d entities, %d edges",
			summary.Duration.Round(time.Millisecond),
			summary.ChunksSucceeded,
			summary.ChunksTotal,
			summary.EntitiesUpserted,
			summary.EdgesUpserted,
		)
	}

	if *ingestOnly {
		return
	}

	api := NewAPIServer(store, ingester, envOrDefault("CORS_ORIGIN", "*"), logger)
	srv := &http.Server{
		Addr:              *apiAddr,
		Handler:           api.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		// Generous WriteTimeout to accommodate synchronous POST /ingest calls on CPU inference.
		WriteTimeout: 10 * time.Minute,
		IdleTimeout:  60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Printf("GraphRAG API server listening on http://localhost%s", *apiAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		logger.Fatalf("http server error: %v", err)
	case <-ctx.Done():
		logger.Println("shutdown signal received; draining HTTP server...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Printf("graceful shutdown error: %v", err)
		}
	}
}

func ensureSchemaWithRetry(ctx context.Context, store GraphStore, logger *log.Logger, maxAttempts int) error {
	var err error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err = store.EnsureSchema(ctx); err == nil {
			return nil
		}
		if attempt < maxAttempts {
			wait := time.Duration(attempt) * 2 * time.Second
			logger.Printf("database schema check attempt %d/%d failed (%v); retrying in %s...", attempt, maxAttempts, err, wait)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
	}
	return err
}

func splitPaths(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envOrInt(key string, fallback int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil {
			return parsed
		}
	}
	return fallback
}
