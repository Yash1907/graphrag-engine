package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
)

// GraphNode represents a node formatted for the Next.js react-force-graph-2d UI.
type GraphNode struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Name   string `json:"name"`
	Degree int    `json:"degree"`
}

// GraphLink represents a directed edge formatted for react-force-graph-2d.
type GraphLink struct {
	Source      string `json:"source"`
	Target      string `json:"target"`
	Type        string `json:"type"`
	Description string `json:"description"`
}

// GraphStats summarizes ontology cardinality for the UI telemetry header.
type GraphStats struct {
	NodeCount int            `json:"node_count"`
	LinkCount int            `json:"link_count"`
	ByLabel   map[string]int `json:"by_label"`
}

// GraphResponse is returned by GET /graph.
type GraphResponse struct {
	Nodes []GraphNode `json:"nodes"`
	Links []GraphLink `json:"links"`
	Stats GraphStats  `json:"stats"`
}

// SearchHit represents a matching document chunk returned from Elasticsearch.
type SearchHit struct {
	ChunkID    string   `json:"chunk_id"`
	SourceFile string   `json:"source_file"`
	ChunkIndex int      `json:"chunk_index"`
	Text       string   `json:"text"`
	Entities   []string `json:"entities"`
	Score      float64  `json:"score"`
}

// HealthStatus reports connectivity of the dual-database architecture.
type HealthStatus struct {
	Status        string `json:"status"`
	Neo4j         string `json:"neo4j"`
	Elasticsearch string `json:"elasticsearch"`
}

// RetrievalResult fuses Elasticsearch BM25 chunks with a multi-hop Neo4j neighborhood subgraph.
type RetrievalResult struct {
	Query        string      `json:"query"`
	Hops         int         `json:"hops"`
	SeedEntities []string    `json:"seed_entities"`
	Chunks       []SearchHit `json:"chunks"`
	Nodes        []GraphNode `json:"nodes"`
	Links        []GraphLink `json:"links"`
}

// GraphStore defines the persistence & retrieval contract over Neo4j and Elasticsearch.
type GraphStore interface {
	EnsureSchema(ctx context.Context) error
	PersistChunkAndGraph(ctx context.Context, chunk TextChunk, graph ExtractedGraph) error
	FetchGraph(ctx context.Context) (GraphResponse, error)
	SearchChunks(ctx context.Context, query string, limit int) ([]SearchHit, error)
	RetrieveHybrid(ctx context.Context, query string, chunkLimit, hops int) (RetrievalResult, error)
	Ping(ctx context.Context) HealthStatus
	Close(ctx context.Context) error
}

// DualStore implements GraphRAG's dual-database architecture:
//   - Neo4j 5.x stores the canonical entity-relationship topology + chunk provenance edges.
//   - Elasticsearch 8.x indexes raw text chunks for fast lexical / BM25 retrieval.
type DualStore struct {
	driver   neo4j.DriverWithContext
	neo4jDB  string
	esURL    string
	esIndex  string
	esClient *http.Client
}

// NewDualStore initializes the Neo4j Bolt driver and Elasticsearch HTTP client.
func NewDualStore(neo4jURI, neo4jUser, neo4jPass, neo4jDB, esURL, esIndex string) (*DualStore, error) {
	if neo4jURI == "" {
		neo4jURI = "bolt://localhost:7687"
	}
	if neo4jUser == "" {
		neo4jUser = "neo4j"
	}
	if neo4jPass == "" {
		neo4jPass = "graphrag_password"
	}
	if neo4jDB == "" {
		neo4jDB = "neo4j"
	}
	if esURL == "" {
		esURL = "http://localhost:9200"
	}
	if esIndex == "" {
		esIndex = "graphrag_chunks"
	}

	driver, err := neo4j.NewDriverWithContext(
		neo4jURI,
		neo4j.BasicAuth(neo4jUser, neo4jPass, ""),
		func(c *neo4j.Config) {
			c.MaxConnectionPoolSize = 20
			c.ConnectionAcquisitionTimeout = 15 * time.Second
		},
	)
	if err != nil {
		return nil, fmt.Errorf("create neo4j driver: %w", err)
	}

	return &DualStore{
		driver:  driver,
		neo4jDB: neo4jDB,
		esURL:   strings.TrimRight(esURL, "/"),
		esIndex: esIndex,
		esClient: &http.Client{
			Timeout: 15 * time.Second,
		},
	}, nil
}

// Close releases the Neo4j driver connection pool.
func (s *DualStore) Close(ctx context.Context) error {
	return s.driver.Close(ctx)
}

// EnsureSchema idempotently initializes Neo4j uniqueness constraints and the Elasticsearch
// chunk index mapping. Constraints prevent duplicate nodes under concurrent worker MERGEs.
func (s *DualStore) EnsureSchema(ctx context.Context) error {
	session := s.driver.NewSession(ctx, neo4j.SessionConfig{DatabaseName: s.neo4jDB})
	defer session.Close(ctx)

	constraints := []string{
		"CREATE CONSTRAINT entity_id_unique IF NOT EXISTS FOR (e:Entity) REQUIRE e.id IS UNIQUE",
		"CREATE CONSTRAINT chunk_id_unique IF NOT EXISTS FOR (c:Chunk) REQUIRE c.id IS UNIQUE",
	}
	for _, cypher := range constraints {
		if _, err := session.ExecuteWrite(ctx, func(tx neo4j.ManagedTransaction) (any, error) {
			res, err := tx.Run(ctx, cypher, nil)
			if err != nil {
				return nil, err
			}
			return res.Consume(ctx)
		}); err != nil {
			return fmt.Errorf("ensure neo4j constraint (%s): %w", cypher, err)
		}
	}

	return s.ensureElasticsearchIndex(ctx)
}

func (s *DualStore) ensureElasticsearchIndex(ctx context.Context) error {
	indexURL := fmt.Sprintf("%s/%s", s.esURL, url.PathEscape(s.esIndex))
	headReq, err := http.NewRequestWithContext(ctx, http.MethodHead, indexURL, nil)
	if err != nil {
		return fmt.Errorf("build es HEAD request: %w", err)
	}
	resp, err := s.esClient.Do(headReq)
	if err != nil {
		return fmt.Errorf("check es index existence: %w", err)
	}
	resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		return nil
	}
	if resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("unexpected es HEAD status %d", resp.StatusCode)
	}

	mapping := map[string]any{
		"settings": map[string]any{
			"number_of_shards":   1,
			"number_of_replicas": 0,
		},
		"mappings": map[string]any{
			"properties": map[string]any{
				"chunk_id":    map[string]any{"type": "keyword"},
				"source_file": map[string]any{"type": "keyword"},
				"chunk_index": map[string]any{"type": "integer"},
				"text":        map[string]any{"type": "text"},
				"entities":    map[string]any{"type": "keyword"},
				"indexed_at":  map[string]any{"type": "date"},
			},
		},
	}

	payload, err := json.Marshal(mapping)
	if err != nil {
		return err
	}
	putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, indexURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	putReq.Header.Set("Content-Type", "application/json")

	putResp, err := s.esClient.Do(putReq)
	if err != nil {
		return fmt.Errorf("create es index: %w", err)
	}
	defer putResp.Body.Close()
	if putResp.StatusCode < 200 || putResp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(putResp.Body, 4096))
		return fmt.Errorf("create es index failed (%d): %s", putResp.StatusCode, string(body))
	}
	return nil
}

// PersistChunkAndGraph idempotently writes the extracted subgraph to Neo4j via Cypher MERGE
// and indexes the raw provenance text chunk in Elasticsearch.
func (s *DualStore) PersistChunkAndGraph(ctx context.Context, chunk TextChunk, graph ExtractedGraph) error {
	if err := s.mergeIntoNeo4j(ctx, chunk, graph); err != nil {
		return err
	}
	if err := s.indexChunkInElasticsearch(ctx, chunk, graph); err != nil {
		return err
	}
	return nil
}

func (s *DualStore) mergeIntoNeo4j(ctx context.Context, chunk TextChunk, graph ExtractedGraph) error {
	session := s.driver.NewSession(ctx, neo4j.SessionConfig{DatabaseName: s.neo4jDB})
	defer session.Close(ctx)

	_, err := session.ExecuteWrite(ctx, func(tx neo4j.ManagedTransaction) (any, error) {
		// 1. Upsert provenance Chunk node so every entity can trace back to source text.
		chunkCypher := `
			MERGE (c:Chunk {id: $chunk_id})
			SET c.source_file = $source_file,
			    c.chunk_index = $chunk_index,
			    c.text = $text,
			    c.updated_at = datetime()
		`
		res, err := tx.Run(ctx, chunkCypher, map[string]any{
			"chunk_id":    chunk.ID,
			"source_file": chunk.SourceFile,
			"chunk_index": chunk.Index,
			"text":        chunk.Text,
		})
		if err != nil {
			return nil, fmt.Errorf("merge chunk node: %w", err)
		}
		if _, err := res.Consume(ctx); err != nil {
			return nil, err
		}

		// 2. Idempotently MERGE each extracted Entity node.
		// Note: Cypher does not support parameterized node labels, so `sanitizeLabel` strictly
		// restricts labels to [A-Za-z_][A-Za-z0-9_]* before interpolation while keeping all
		// user/LLM properties strictly parameterized.
		for _, ent := range graph.Entities {
			safeLabel := sanitizeLabel(ent.Label)
			nodeCypher := fmt.Sprintf(`
				MERGE (n:Entity {id: $id})
				SET n:%s,
				    n.name = $name,
				    n.label = $label,
				    n.updated_at = datetime()
				WITH n
				MATCH (c:Chunk {id: $chunk_id})
				MERGE (n)-[:MENTIONED_IN]->(c)
			`, safeLabel)

			r, err := tx.Run(ctx, nodeCypher, map[string]any{
				"id":       ent.ID,
				"name":     ent.Name,
				"label":    safeLabel,
				"chunk_id": chunk.ID,
			})
			if err != nil {
				return nil, fmt.Errorf("merge entity %q: %w", ent.ID, err)
			}
			if _, err := r.Consume(ctx); err != nil {
				return nil, err
			}
		}

		// 3. Idempotently MERGE each directed Relationship between existing Entity nodes.
		for _, rel := range graph.Relationships {
			safeType := sanitizeRelType(rel.Type)
			edgeCypher := fmt.Sprintf(`
				MERGE (a:Entity {id: $source})
				ON CREATE SET a.name = $source, a.label = "Concept"
				MERGE (b:Entity {id: $target})
				ON CREATE SET b.name = $target, b.label = "Concept"
				MERGE (a)-[r:%s]->(b)
				SET r.description = CASE
				        WHEN $description <> "" THEN $description
				        ELSE coalesce(r.description, "")
				    END,
				    r.chunk_id = $chunk_id,
				    r.updated_at = datetime()
			`, safeType)

			r, err := tx.Run(ctx, edgeCypher, map[string]any{
				"source":      rel.Source,
				"target":      rel.Target,
				"description": rel.Description,
				"chunk_id":    chunk.ID,
			})
			if err != nil {
				return nil, fmt.Errorf("merge relationship (%s)-[%s]->(%s): %w", rel.Source, safeType, rel.Target, err)
			}
			if _, err := r.Consume(ctx); err != nil {
				return nil, err
			}
		}

		return nil, nil
	})

	return err
}

func (s *DualStore) indexChunkInElasticsearch(ctx context.Context, chunk TextChunk, graph ExtractedGraph) error {
	entityNames := make([]string, 0, len(graph.Entities))
	for _, e := range graph.Entities {
		entityNames = append(entityNames, e.Name)
	}

	doc := map[string]any{
		"chunk_id":    chunk.ID,
		"source_file": chunk.SourceFile,
		"chunk_index": chunk.Index,
		"text":        chunk.Text,
		"entities":    entityNames,
		"indexed_at":  time.Now().UTC().Format(time.RFC3339),
	}

	payload, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("marshal es chunk document: %w", err)
	}

	// Deterministic PUT /_doc/{chunk_id} guarantees idempotent re-indexing on retries.
	docURL := fmt.Sprintf("%s/%s/_doc/%s", s.esURL, url.PathEscape(s.esIndex), url.PathEscape(chunk.ID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, docURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build es PUT request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.esClient.Do(req)
	if err != nil {
		return fmt.Errorf("send chunk to elasticsearch: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("elasticsearch returned HTTP %d: %s", resp.StatusCode, string(body))
	}
	return nil
}

// FetchGraph queries Neo4j for all Entity nodes and entity-to-entity relationships,
// excluding internal Chunk provenance nodes so the UI displays the clean domain ontology.
func (s *DualStore) FetchGraph(ctx context.Context) (GraphResponse, error) {
	session := s.driver.NewSession(ctx, neo4j.SessionConfig{
		DatabaseName: s.neo4jDB,
		AccessMode:   neo4j.AccessModeRead,
	})
	defer session.Close(ctx)

	result, err := session.ExecuteRead(ctx, func(tx neo4j.ManagedTransaction) (any, error) {
		nodesRes, err := tx.Run(ctx, `
			MATCH (n:Entity)
			OPTIONAL MATCH (n)-[r]-(m:Entity)
			RETURN n.id AS id,
			       coalesce(n.label, "Concept") AS label,
			       coalesce(n.name, n.id) AS name,
			       count(DISTINCT r) AS degree
			ORDER BY degree DESC, name ASC
		`, nil)
		if err != nil {
			return nil, fmt.Errorf("query neo4j nodes: %w", err)
		}

		nodes := make([]GraphNode, 0)
		byLabel := make(map[string]int)
		for nodesRes.Next(ctx) {
			rec := nodesRes.Record()
			id, _ := rec.Get("id")
			label, _ := rec.Get("label")
			name, _ := rec.Get("name")
			degRaw, _ := rec.Get("degree")

			labelStr := fmt.Sprintf("%v", label)
			degInt := 0
			if d, ok := degRaw.(int64); ok {
				degInt = int(d)
			}

			nodes = append(nodes, GraphNode{
				ID:     fmt.Sprintf("%v", id),
				Label:  labelStr,
				Name:   fmt.Sprintf("%v", name),
				Degree: degInt,
			})
			byLabel[labelStr]++
		}
		if err := nodesRes.Err(); err != nil {
			return nil, err
		}

		linksRes, err := tx.Run(ctx, `
			MATCH (a:Entity)-[r]->(b:Entity)
			RETURN a.id AS source,
			       b.id AS target,
			       type(r) AS relType,
			       coalesce(r.description, "") AS description
		`, nil)
		if err != nil {
			return nil, fmt.Errorf("query neo4j links: %w", err)
		}

		links := make([]GraphLink, 0)
		for linksRes.Next(ctx) {
			rec := linksRes.Record()
			src, _ := rec.Get("source")
			tgt, _ := rec.Get("target")
			relType, _ := rec.Get("relType")
			desc, _ := rec.Get("description")

			links = append(links, GraphLink{
				Source:      fmt.Sprintf("%v", src),
				Target:      fmt.Sprintf("%v", tgt),
				Type:        fmt.Sprintf("%v", relType),
				Description: fmt.Sprintf("%v", desc),
			})
		}
		if err := linksRes.Err(); err != nil {
			return nil, err
		}

		return GraphResponse{
			Nodes: nodes,
			Links: links,
			Stats: GraphStats{
				NodeCount: len(nodes),
				LinkCount: len(links),
				ByLabel:   byLabel,
			},
		}, nil
	})
	if err != nil {
		return GraphResponse{}, err
	}
	return result.(GraphResponse), nil
}

// SearchChunks executes a lexical multi_match query against Elasticsearch 8.x for RAG context.
func (s *DualStore) SearchChunks(ctx context.Context, query string, limit int) ([]SearchHit, error) {
	if strings.TrimSpace(query) == "" {
		return []SearchHit{}, nil
	}
	if limit <= 0 || limit > 50 {
		limit = 10
	}

	esQuery := map[string]any{
		"size": limit,
		"query": map[string]any{
			"multi_match": map[string]any{
				"query":  query,
				"fields": []string{"text^2", "entities^1.5", "source_file"},
			},
		},
	}

	payload, err := json.Marshal(esQuery)
	if err != nil {
		return nil, err
	}

	searchURL := fmt.Sprintf("%s/%s/_search", s.esURL, url.PathEscape(s.esIndex))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, searchURL, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.esClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("query elasticsearch: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return []SearchHit{}, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("elasticsearch search error (%d): %s", resp.StatusCode, string(body))
	}

	var raw struct {
		Hits struct {
			Hits []struct {
				Score  float64 `json:"_score"`
				Source struct {
					ChunkID    string   `json:"chunk_id"`
					SourceFile string   `json:"source_file"`
					ChunkIndex int      `json:"chunk_index"`
					Text       string   `json:"text"`
					Entities   []string `json:"entities"`
				} `json:"_source"`
			} `json:"hits"`
		} `json:"hits"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode es search response: %w", err)
	}

	hits := make([]SearchHit, 0, len(raw.Hits.Hits))
	for _, h := range raw.Hits.Hits {
		hits = append(hits, SearchHit{
			ChunkID:    h.Source.ChunkID,
			SourceFile: h.Source.SourceFile,
			ChunkIndex: h.Source.ChunkIndex,
			Text:       h.Source.Text,
			Entities:   h.Source.Entities,
			Score:      h.Score,
		})
	}
	return hits, nil
}

// RetrieveHybrid executes true GraphRAG hybrid retrieval:
//  1. Lexical BM25 search against Elasticsearch to surface top-k seed chunks and entity names.
//  2. Seed entity matching against Neo4j by query tokens and chunk-linked entities.
//  3. Bounded 1-to-N hop Cypher traversal from seed entities to surface cross-chunk bridges.
func (s *DualStore) RetrieveHybrid(ctx context.Context, query string, chunkLimit, hops int) (RetrievalResult, error) {
	if chunkLimit <= 0 || chunkLimit > 20 {
		chunkLimit = 2
	}
	if hops <= 0 || hops > 3 {
		hops = 2
	}

	res := RetrievalResult{
		Query:        query,
		Hops:         hops,
		SeedEntities: []string{},
		Chunks:       []SearchHit{},
		Nodes:        []GraphNode{},
		Links:        []GraphLink{},
	}

	hits, err := s.SearchChunks(ctx, query, chunkLimit)
	if err != nil {
		return res, err
	}
	res.Chunks = hits

	seedNamesMap := make(map[string]struct{})
	for _, h := range hits {
		for _, ent := range h.Entities {
			if trimmed := strings.TrimSpace(ent); trimmed != "" {
				seedNamesMap[strings.ToLower(trimmed)] = struct{}{}
			}
		}
	}

	// Tokenize query terms (>2 chars) to catch entity names mentioned directly in the question.
	queryTokens := make([]string, 0)
	for _, tok := range strings.Fields(strings.ToLower(query)) {
		cleaned := strings.Trim(tok, ".,?!:;\"'()")
		if len(cleaned) > 2 {
			queryTokens = append(queryTokens, cleaned)
		}
	}

	seedList := make([]string, 0, len(seedNamesMap))
	for name := range seedNamesMap {
		seedList = append(seedList, name)
	}

	session := s.driver.NewSession(ctx, neo4j.SessionConfig{
		DatabaseName: s.neo4jDB,
		AccessMode:   neo4j.AccessModeRead,
	})
	defer session.Close(ctx)

	graphPart, err := session.ExecuteRead(ctx, func(tx neo4j.ManagedTransaction) (any, error) {
		seedRes, err := tx.Run(ctx, `
			MATCH (e:Entity)
			WHERE toLower(e.name) IN $seedNames
			   OR any(tok IN $tokens WHERE toLower(e.name) CONTAINS tok)
			RETURN DISTINCT e.id AS id, coalesce(e.name, e.id) AS name
		`, map[string]any{
			"seedNames": seedList,
			"tokens":    queryTokens,
		})
		if err != nil {
			return nil, fmt.Errorf("match hybrid seed entities: %w", err)
		}

		seedIDs := make([]string, 0)
		matchedSeedNames := make([]string, 0)
		for seedRes.Next(ctx) {
			rec := seedRes.Record()
			id, _ := rec.Get("id")
			name, _ := rec.Get("name")
			seedIDs = append(seedIDs, fmt.Sprintf("%v", id))
			matchedSeedNames = append(matchedSeedNames, fmt.Sprintf("%v", name))
		}
		if err := seedRes.Err(); err != nil {
			return nil, err
		}

		if len(seedIDs) == 0 {
			return RetrievalResult{SeedEntities: matchedSeedNames, Nodes: []GraphNode{}, Links: []GraphLink{}}, nil
		}

		// Bounded variable-length Cypher traversal (1..hops) strictly across Entity nodes
		// and semantic edges (excluding internal :Chunk / :MENTIONED_IN provenance links).
		hopCypher := fmt.Sprintf(`
			MATCH (s:Entity) WHERE s.id IN $seedIDs
			MATCH p = (s)-[r*1..%d]-(n:Entity)
			WHERE all(node IN nodes(p) WHERE node:Entity)
			  AND none(rel IN relationships(p) WHERE type(rel) = "MENTIONED_IN")
			UNWIND nodes(p) AS node
			UNWIND relationships(p) AS rel
			WITH collect(DISTINCT node) AS allNodes, collect(DISTINCT rel) AS allRels
			RETURN [x IN allNodes | {id: x.id, label: coalesce(x.label, "Concept"), name: coalesce(x.name, x.id)}] AS nodes,
			       [e IN allRels | {source: startNode(e).id, target: endNode(e).id, type: type(e), description: coalesce(e.description, "")}] AS links
		`, hops)

		subRes, err := tx.Run(ctx, hopCypher, map[string]any{"seedIDs": seedIDs})
		if err != nil {
			return nil, fmt.Errorf("traverse hybrid subgraph: %w", err)
		}

		nodes := make([]GraphNode, 0)
		links := make([]GraphLink, 0)
		if subRes.Next(ctx) {
			rec := subRes.Record()
			if rawNodes, ok := rec.Get("nodes"); ok && rawNodes != nil {
				if list, ok := rawNodes.([]any); ok {
					for _, item := range list {
						if m, ok := item.(map[string]any); ok {
							nodes = append(nodes, GraphNode{
								ID:    fmt.Sprintf("%v", m["id"]),
								Label: fmt.Sprintf("%v", m["label"]),
								Name:  fmt.Sprintf("%v", m["name"]),
							})
						}
					}
				}
			}
			if rawLinks, ok := rec.Get("links"); ok && rawLinks != nil {
				if list, ok := rawLinks.([]any); ok {
					for _, item := range list {
						if m, ok := item.(map[string]any); ok {
							links = append(links, GraphLink{
								Source:      fmt.Sprintf("%v", m["source"]),
								Target:      fmt.Sprintf("%v", m["target"]),
								Type:        fmt.Sprintf("%v", m["type"]),
								Description: fmt.Sprintf("%v", m["description"]),
							})
						}
					}
				}
			}
		}
		if err := subRes.Err(); err != nil {
			return nil, err
		}

		return RetrievalResult{
			SeedEntities: matchedSeedNames,
			Nodes:        nodes,
			Links:        links,
		}, nil
	})
	if err != nil {
		return res, err
	}

	sub := graphPart.(RetrievalResult)
	res.SeedEntities = sub.SeedEntities
	res.Nodes = sub.Nodes
	res.Links = sub.Links
	return res, nil
}

// Ping reports live health of both Neo4j and Elasticsearch.
func (s *DualStore) Ping(ctx context.Context) HealthStatus {
	status := HealthStatus{
		Status:        "ok",
		Neo4j:         "ok",
		Elasticsearch: "ok",
	}

	if err := s.driver.VerifyConnectivity(ctx); err != nil {
		status.Neo4j = err.Error()
		status.Status = "degraded"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.esURL+"/_cluster/health", nil)
	if err != nil {
		status.Elasticsearch = err.Error()
		status.Status = "degraded"
		return status
	}
	resp, err := s.esClient.Do(req)
	if err != nil {
		status.Elasticsearch = err.Error()
		status.Status = "degraded"
		return status
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		status.Elasticsearch = fmt.Sprintf("http %d", resp.StatusCode)
		status.Status = "degraded"
	}

	return status
}
