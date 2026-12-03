package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
)

// TextChunk represents an immutable, deterministically identified slice of unstructured text.
// Deterministic IDs enable idempotent re-ingestion across both Neo4j and Elasticsearch.
type TextChunk struct {
	ID         string `json:"chunk_id"`
	SourceFile string `json:"source_file"`
	Index      int    `json:"chunk_index"`
	Text       string `json:"text"`
}

// IngestConfig controls chunking geometry and worker pool concurrency.
type IngestConfig struct {
	Workers      int
	ChunkSize    int
	ChunkOverlap int
}

// DefaultIngestConfig returns balanced defaults for local Llama 3 8B inference.
// A 4-worker pool keeps Ollama saturated without causing excessive memory pressure or timeouts.
func DefaultIngestConfig() IngestConfig {
	return IngestConfig{
		Workers:      4,
		ChunkSize:    900,
		ChunkOverlap: 120,
	}
}

// IngestSummary captures observability metrics for an ingestion run.
type IngestSummary struct {
	FilesProcessed     int           `json:"files_processed"`
	ChunksTotal        int           `json:"chunks_total"`
	ChunksSucceeded    int           `json:"chunks_succeeded"`
	ChunksFailed       int           `json:"chunks_failed"`
	EntitiesUpserted   int           `json:"entities_upserted"`
	EdgesUpserted      int           `json:"edges_upserted"`
	DurationMillis     int64         `json:"duration_ms"`
	Errors             []string      `json:"errors,omitempty"`
	Duration           time.Duration `json:"-"`
}

type chunkResult struct {
	chunk    TextChunk
	entities int
	edges    int
	err      error
}

// Ingester orchestrates concurrent file reading, sliding-window text chunking,
// bounded worker-pool LLM extraction, and dual-database persistence.
type Ingester struct {
	cfg       IngestConfig
	extractor Extractor
	store     GraphStore
	logger    *log.Logger
}

// NewIngester constructs a pipeline coordinator with normalized concurrency bounds.
func NewIngester(cfg IngestConfig, extractor Extractor, store GraphStore, logger *log.Logger) *Ingester {
	if cfg.Workers <= 0 {
		cfg.Workers = 4
	}
	if cfg.ChunkSize <= 0 {
		cfg.ChunkSize = 900
	}
	if cfg.ChunkOverlap < 0 || cfg.ChunkOverlap >= cfg.ChunkSize {
		cfg.ChunkOverlap = cfg.ChunkSize / 6
	}
	if logger == nil {
		logger = log.Default()
	}
	return &Ingester{
		cfg:       cfg,
		extractor: extractor,
		store:     store,
		logger:    logger,
	}
}

// IngestFiles concurrently reads one or more files, streams chunks into a bounded
// worker pool, and aggregates extraction + storage results.
func (ing *Ingester) IngestFiles(ctx context.Context, paths []string) (IngestSummary, error) {
	start := time.Now()
	summary := IngestSummary{FilesProcessed: len(paths)}
	if len(paths) == 0 {
		return summary, nil
	}

	// Buffered job channel provides backpressure so file readers do not buffer unbounded
	// chunks in memory if LLM inference is slower than disk I/O.
	jobs := make(chan TextChunk, ing.cfg.Workers*2)
	results := make(chan chunkResult, ing.cfg.Workers*2)

	// Stage 1: Spawn fixed-size worker pool of goroutines consuming from `jobs`.
	var workerWG sync.WaitGroup
	for w := 0; w < ing.cfg.Workers; w++ {
		workerWG.Add(1)
		go func(workerID int) {
			defer workerWG.Done()
			for chunk := range jobs {
				if ctx.Err() != nil {
					results <- chunkResult{chunk: chunk, err: ctx.Err()}
					continue
				}
				ing.logger.Printf("[worker-%d] extracting ontology from chunk %s (%d chars)", workerID, chunk.ID, len(chunk.Text))
				graph, err := ing.extractor.Extract(ctx, chunk.Text)
				if err != nil {
					results <- chunkResult{chunk: chunk, err: fmt.Errorf("extract chunk %s: %w", chunk.ID, err)}
					continue
				}
				if err := ing.store.PersistChunkAndGraph(ctx, chunk, graph); err != nil {
					results <- chunkResult{chunk: chunk, err: fmt.Errorf("persist chunk %s: %w", chunk.ID, err)}
					continue
				}
				results <- chunkResult{
					chunk:    chunk,
					entities: len(graph.Entities),
					edges:    len(graph.Relationships),
				}
			}
		}(w + 1)
	}

	// Stage 2: Concurrently read files and stream paragraph/sentence-aligned chunks into `jobs`.
	var readerWG sync.WaitGroup
	var readErrMu sync.Mutex
	var readErrors []string

	for _, path := range paths {
		readerWG.Add(1)
		go func(filePath string) {
			defer readerWG.Done()
			chunks, err := readAndChunkFile(filePath, ing.cfg.ChunkSize, ing.cfg.ChunkOverlap)
			if err != nil {
				readErrMu.Lock()
				readErrors = append(readErrors, fmt.Sprintf("read %s: %v", filePath, err))
				readErrMu.Unlock()
				return
			}
			for _, ch := range chunks {
				select {
				case <-ctx.Done():
					return
				case jobs <- ch:
				}
			}
		}(path)
	}

	// Close `jobs` once all file readers finish, then close `results` once all workers drain.
	go func() {
		readerWG.Wait()
		close(jobs)
		workerWG.Wait()
		close(results)
	}()

	for res := range results {
		summary.ChunksTotal++
		if res.err != nil {
			summary.ChunksFailed++
			summary.Errors = append(summary.Errors, res.err.Error())
			ing.logger.Printf("[ingest] chunk %s failed: %v", res.chunk.ID, res.err)
			continue
		}
		summary.ChunksSucceeded++
		summary.EntitiesUpserted += res.entities
		summary.EdgesUpserted += res.edges
		ing.logger.Printf("[ingest] chunk %s committed (%d entities, %d relationships)", res.chunk.ID, res.entities, res.edges)
	}

	if len(readErrors) > 0 {
		summary.Errors = append(summary.Errors, readErrors...)
	}

	summary.Duration = time.Since(start)
	summary.DurationMillis = summary.Duration.Milliseconds()

	if summary.ChunksSucceeded == 0 && len(summary.Errors) > 0 {
		return summary, fmt.Errorf("ingestion failed across all chunks: %s", strings.Join(summary.Errors, "; "))
	}
	return summary, nil
}

// IngestRawText processes an in-memory text payload (used by POST /ingest) through the same
// chunker and worker pool pipeline.
func (ing *Ingester) IngestRawText(ctx context.Context, sourceName, text string) (IngestSummary, error) {
	start := time.Now()
	if sourceName == "" {
		sourceName = "api-upload"
	}
	chunks := ChunkText(sourceName, text, ing.cfg.ChunkSize, ing.cfg.ChunkOverlap)
	summary := IngestSummary{
		FilesProcessed: 1,
		ChunksTotal:    len(chunks),
	}
	if len(chunks) == 0 {
		return summary, nil
	}

	jobs := make(chan TextChunk, len(chunks))
	results := make(chan chunkResult, len(chunks))

	workerCount := ing.cfg.Workers
	if len(chunks) < workerCount {
		workerCount = len(chunks)
	}

	var wg sync.WaitGroup
	for w := 0; w < workerCount; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for chunk := range jobs {
				graph, err := ing.extractor.Extract(ctx, chunk.Text)
				if err != nil {
					results <- chunkResult{chunk: chunk, err: err}
					continue
				}
				if err := ing.store.PersistChunkAndGraph(ctx, chunk, graph); err != nil {
					results <- chunkResult{chunk: chunk, err: err}
					continue
				}
				results <- chunkResult{
					chunk:    chunk,
					entities: len(graph.Entities),
					edges:    len(graph.Relationships),
				}
			}
		}()
	}

	for _, ch := range chunks {
		jobs <- ch
	}
	close(jobs)
	wg.Wait()
	close(results)

	for res := range results {
		if res.err != nil {
			summary.ChunksFailed++
			summary.Errors = append(summary.Errors, res.err.Error())
		} else {
			summary.ChunksSucceeded++
			summary.EntitiesUpserted += res.entities
			summary.EdgesUpserted += res.edges
		}
	}

	summary.Duration = time.Since(start)
	summary.DurationMillis = summary.Duration.Milliseconds()
	if summary.ChunksSucceeded == 0 && len(summary.Errors) > 0 {
		return summary, fmt.Errorf("raw text ingestion failed: %s", strings.Join(summary.Errors, "; "))
	}
	return summary, nil
}

// readAndChunkFile streams a file line-by-line via bufio.Scanner so arbitrarily large
// documents can be ingested without brittle encoding assumptions, then splits into chunks.
func readAndChunkFile(path string, chunkSize, overlap int) ([]TextChunk, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var sb strings.Builder
	scanner := bufio.NewScanner(f)
	// Support paragraphs up to 1 MiB per line.
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		sb.WriteString(scanner.Text())
		sb.WriteByte('\n')
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	return ChunkText(filepath.Base(path), sb.String(), chunkSize, overlap), nil
}

// ChunkText splits unstructured text into overlapping, boundary-aware chunks.
// It prefers paragraph boundaries first, then sentence/whitespace boundaries, so entity
// mentions are not severed mid-word or mid-sentence across chunk splits.
func ChunkText(sourceFile, content string, chunkSize, overlap int) []TextChunk {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return nil
	}
	if chunkSize <= 0 {
		chunkSize = 900
	}
	if overlap < 0 || overlap >= chunkSize {
		overlap = 0
	}

	paragraphs := splitParagraphs(trimmed)
	var rawChunks []string
	var current strings.Builder

	flushCurrent := func() {
		text := strings.TrimSpace(current.String())
		if text != "" {
			rawChunks = append(rawChunks, text)
		}
		current.Reset()
	}

	for _, para := range paragraphs {
		if len(para) > chunkSize {
			// Flush accumulated smaller paragraphs before windowing an oversized paragraph.
			if current.Len() > 0 {
				flushCurrent()
			}
			rawChunks = append(rawChunks, windowSplit(para, chunkSize, overlap)...)
			continue
		}

		if current.Len() > 0 && current.Len()+2+len(para) > chunkSize {
			prevText := current.String()
			flushCurrent()
			// Seed next chunk with trailing overlap from previous chunk for cross-boundary coreference.
			if overlap > 0 {
				tail := trailingOverlap(prevText, overlap)
				if tail != "" {
					current.WriteString(tail)
					current.WriteString("\n\n")
				}
			}
		}

		if current.Len() > 0 {
			current.WriteString("\n\n")
		}
		current.WriteString(para)
	}
	flushCurrent()

	chunks := make([]TextChunk, 0, len(rawChunks))
	for i, text := range rawChunks {
		chunks = append(chunks, TextChunk{
			ID:         deterministicChunkID(sourceFile, i, text),
			SourceFile: sourceFile,
			Index:      i,
			Text:       text,
		})
	}
	return chunks
}

func splitParagraphs(s string) []string {
	normalized := strings.ReplaceAll(s, "\r\n", "\n")
	parts := strings.Split(normalized, "\n\n")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func windowSplit(text string, chunkSize, overlap int) []string {
	runes := []rune(text)
	if len(runes) <= chunkSize {
		return []string{text}
	}
	var out []string
	step := chunkSize - overlap
	if step <= 0 {
		step = chunkSize
	}

	for start := 0; start < len(runes); {
		end := start + chunkSize
		if end >= len(runes) {
			out = append(out, strings.TrimSpace(string(runes[start:])))
			break
		}
		// Snap backward to a sentence or whitespace boundary where possible.
		cut := end
		for i := end; i > start+chunkSize/2; i-- {
			if runes[i-1] == '.' || runes[i-1] == '\n' || unicode.IsSpace(runes[i-1]) {
				cut = i
				break
			}
		}
		piece := strings.TrimSpace(string(runes[start:cut]))
		if piece != "" {
			out = append(out, piece)
		}
		nextStart := cut - overlap
		if nextStart <= start {
			nextStart = start + step
		}
		start = nextStart
	}
	return out
}

func trailingOverlap(s string, overlap int) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= overlap {
		return string(runes)
	}
	start := len(runes) - overlap
	for i := start; i < len(runes); i++ {
		if unicode.IsSpace(runes[i]) {
			start = i + 1
			break
		}
	}
	return strings.TrimSpace(string(runes[start:]))
}

func deterministicChunkID(sourceFile string, index int, text string) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%s", sourceFile, index, text)))
	return fmt.Sprintf("%s-%04d-%s", slugifyID(sourceFile), index, hex.EncodeToString(h[:4]))
}
