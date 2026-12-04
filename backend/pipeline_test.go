package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestParseAndNormalizeGraph(t *testing.T) {
	raw := "Here is the JSON:\n```json\n" + `{
		"entities": [
			{"id": "Aethelgard Corp!", "label": "company", "name": "Aethelgard Corp"},
			{"id": "typhoon_kestrel", "label": "Risk", "name": "Typhoon Kestrel"}
		],
		"relationships": [
			{"source": "Aethelgard Corp", "target": "typhoon_kestrel", "type": "impacted by", "description": "Fab 14 shutdown"},
			{"source": "aethelgard_corp", "target": "Hsinchu Hub", "type": "located-in", "description": "HQ location"}
		]
	}` + "\n```"

	graph, err := parseAndNormalizeGraph(raw)
	if err != nil {
		t.Fatalf("expected valid normalized graph, got error: %v", err)
	}

	if len(graph.Entities) != 3 {
		t.Fatalf("expected 3 entities (including synthesized endpoint), got %d", len(graph.Entities))
	}
	if graph.Entities[0].Label != "Company" {
		t.Errorf("expected PascalCase label 'Company', got %q", graph.Entities[0].Label)
	}
	if graph.Entities[0].ID != "aethelgard_corp" {
		t.Errorf("expected slugified ID 'aethelgard_corp', got %q", graph.Entities[0].ID)
	}

	if len(graph.Relationships) != 2 {
		t.Fatalf("expected 2 relationships, got %d", len(graph.Relationships))
	}
	if graph.Relationships[0].Source != "aethelgard_corp" || graph.Relationships[0].Type != "IMPACTED_BY" {
		t.Errorf("unexpected first relationship: %+v", graph.Relationships[0])
	}
	if graph.Relationships[1].Type != "LOCATED_IN" || graph.Relationships[1].Target != "hsinchu_hub" {
		t.Errorf("unexpected second relationship: %+v", graph.Relationships[1])
	}
}

func TestChunkTextBoundaryAware(t *testing.T) {
	sample := "Paragraph one discusses Aethelgard Semiconductor Corp and Fab 14 operations in Taiwan.\n\n" +
		"Paragraph two covers Borealis Foundry Ltd in Dresden and Meridian Logistics air-freight corridors.\n\n" +
		"Paragraph three details Veridian Risk Analytics auditing Selenite Mining Co in Western Australia."

	chunks := ChunkText("sample_report.txt", sample, 120, 20)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}
	for i, ch := range chunks {
		if ch.Index != i {
			t.Errorf("expected chunk index %d, got %d", i, ch.Index)
		}
		if ch.ID == "" || ch.Text == "" {
			t.Errorf("chunk %d has empty ID or text", i)
		}
	}
}

type mockExtractor struct{}

func (m *mockExtractor) Extract(_ context.Context, text string) (ExtractedGraph, error) {
	return ExtractedGraph{
		Entities: []Entity{
			{ID: "apex_robotics", Label: "Company", Name: "Apex Robotics Inc."},
			{ID: "buffer_depletion", Label: "Risk", Name: "22-Day Buffer Depletion"},
		},
		Relationships: []Relationship{
			{
				Source:      "apex_robotics",
				Target:      "buffer_depletion",
				Type:        "FACES_RISK",
				Description: truncateForLog(text, 40),
			},
		},
	}, nil
}

type mockStore struct {
	mu     sync.Mutex
	chunks []TextChunk
	graph  GraphResponse
}

func (m *mockStore) EnsureSchema(_ context.Context) error { return nil }

func (m *mockStore) PersistChunkAndGraph(_ context.Context, chunk TextChunk, graph ExtractedGraph) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.chunks = append(m.chunks, chunk)
	for _, e := range graph.Entities {
		m.graph.Nodes = append(m.graph.Nodes, GraphNode{ID: e.ID, Label: e.Label, Name: e.Name, Degree: 1})
	}
	for _, r := range graph.Relationships {
		m.graph.Links = append(m.graph.Links, GraphLink{Source: r.Source, Target: r.Target, Type: r.Type, Description: r.Description})
	}
	m.graph.Stats = GraphStats{NodeCount: len(m.graph.Nodes), LinkCount: len(m.graph.Links)}
	return nil
}

func (m *mockStore) FetchGraph(_ context.Context) (GraphResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.graph, nil
}

func (m *mockStore) SearchChunks(_ context.Context, query string, _ int) ([]SearchHit, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var hits []SearchHit
	for _, ch := range m.chunks {
		hits = append(hits, SearchHit{
			ChunkID:    ch.ID,
			SourceFile: ch.SourceFile,
			ChunkIndex: ch.Index,
			Text:       ch.Text,
			Score:      1.0,
		})
	}
	return hits, nil
}

func (m *mockStore) RetrieveHybrid(ctx context.Context, query string, limit, hops int) (RetrievalResult, error) {
	hits, err := m.SearchChunks(ctx, query, limit)
	if err != nil {
		return RetrievalResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return RetrievalResult{
		Query:  query,
		Hops:   hops,
		Chunks: hits,
		Nodes:  m.graph.Nodes,
		Links:  m.graph.Links,
	}, nil
}

func (m *mockStore) Ping(_ context.Context) HealthStatus {
	return HealthStatus{Status: "ok", Neo4j: "ok", Elasticsearch: "ok"}
}

func (m *mockStore) Close(_ context.Context) error { return nil }

func TestIngesterWorkerPoolAndAPI(t *testing.T) {
	tmpDir := t.TempDir()
	reportPath := filepath.Join(tmpDir, "report.txt")
	content := "First paragraph about Apex Robotics.\n\nSecond paragraph about Borealis Foundry."
	if err := os.WriteFile(reportPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	store := &mockStore{}
	ing := NewIngester(IngestConfig{Workers: 2, ChunkSize: 45, ChunkOverlap: 5}, &mockExtractor{}, store, nil)

	summary, err := ing.IngestFiles(context.Background(), []string{reportPath})
	if err != nil {
		t.Fatalf("IngestFiles failed: %v", err)
	}
	if summary.ChunksSucceeded == 0 || summary.ChunksFailed != 0 {
		t.Fatalf("unexpected ingest summary: %+v", summary)
	}

	api := NewAPIServer(store, ing, "*", nil)
	handler := api.Handler()

	// Verify GET /graph
	req := httptest.NewRequest(http.MethodGet, "/graph", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /graph status = %d, want 200", rec.Code)
	}
	var graphResp GraphResponse
	if err := json.NewDecoder(rec.Body).Decode(&graphResp); err != nil {
		t.Fatalf("decode /graph: %v", err)
	}
	if len(graphResp.Nodes) == 0 || len(graphResp.Links) == 0 {
		t.Fatalf("expected non-empty graph response, got %+v", graphResp)
	}

	// Verify GET /health
	hReq := httptest.NewRequest(http.MethodGet, "/health", nil)
	hRec := httptest.NewRecorder()
	handler.ServeHTTP(hRec, hReq)
	if hRec.Code != http.StatusOK {
		t.Fatalf("GET /health status = %d, want 200", hRec.Code)
	}

	// Verify GET /retrieve
	rReq := httptest.NewRequest(http.MethodGet, "/retrieve?q=Apex&hops=2", nil)
	rRec := httptest.NewRecorder()
	handler.ServeHTTP(rRec, rReq)
	if rRec.Code != http.StatusOK {
		t.Fatalf("GET /retrieve status = %d, want 200", rRec.Code)
	}

	// Verify POST /ingest
	postBody := bytes.NewBufferString(`{"source":"manual.txt","text":"Helios Specialty Materials supplies silicon carbide."}`)
	pReq := httptest.NewRequest(http.MethodPost, "/ingest", postBody)
	pRec := httptest.NewRecorder()
	handler.ServeHTTP(pRec, pReq)
	if pRec.Code != http.StatusOK {
		t.Fatalf("POST /ingest status = %d, want 200, body=%s", pRec.Code, pRec.Body.String())
	}
}
