package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Entity represents a normalized domain node extracted from unstructured text.
// Keeping a flat, canonical schema makes downstream Neo4j Cypher MERGE operations
// and frontend force-graph rendering deterministic.
type Entity struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Name  string `json:"name"`
}

// Relationship represents a directed semantic edge between two extracted entities.
type Relationship struct {
	Source      string `json:"source"`
	Target      string `json:"target"`
	Type        string `json:"type"`
	Description string `json:"description"`
}

// ExtractedGraph is the strict JSON ontology schema enforced on the local LLM.
type ExtractedGraph struct {
	Entities      []Entity       `json:"entities"`
	Relationships []Relationship `json:"relationships"`
}

// Extractor defines the contract for turning raw text chunks into structured subgraphs.
// Defining this as an interface decouples the concurrent ingestion pipeline from Ollama,
// enabling deterministic unit tests and future model-provider swaps (e.g., vLLM, OpenAI).
type Extractor interface {
	Extract(ctx context.Context, text string) (ExtractedGraph, error)
}

// OllamaExtractor calls a local Ollama inference endpoint (Llama 3 8B) to perform
// zero-shot entity and relationship extraction using constrained JSON generation.
type OllamaExtractor struct {
	Endpoint   string
	Model      string
	Client     *http.Client
	MaxRetries int
}

// NewOllamaExtractor constructs an extractor configured for local Llama 3 inference.
func NewOllamaExtractor(endpoint, model string) *OllamaExtractor {
	if endpoint == "" {
		endpoint = "http://localhost:11434/api/generate"
	}
	if model == "" {
		model = "llama3"
	}
	return &OllamaExtractor{
		Endpoint: endpoint,
		Model:    model,
		// CPU-only local Llama 3 8B inference runs at ~4-6 tokens/sec (~90-180s per chunk,
		// or longer when workers queue behind Ollama's runner); 10m prevents premature timeouts.
		Client: &http.Client{
			Timeout: 10 * time.Minute,
		},
		MaxRetries: 2,
	}
}

// strictExtractionSystemPrompt enforces an ontology contract inspired by Microsoft GraphRAG
// and Snorkel-style programmatic weak supervision: constrain output vocabulary and structure
// at inference time so downstream graph writes remain idempotent and injection-safe.
const strictExtractionSystemPrompt = `You are a precision knowledge-graph extraction engine.
Your ONLY task is to extract entities and directed relationships from the input text.

STRICT OUTPUT RULES:
1. Output ONLY valid JSON. Do NOT include markdown code fences, prose, explanations, or trailing text.
2. Conform EXACTLY to this JSON schema:
{
  "entities": [
    {"id": "snake_case_unique_id", "label": "PascalCaseType", "name": "Human Readable Name"}
  ],
  "relationships": [
    {"source": "source_entity_id", "target": "target_entity_id", "type": "UPPER_SNAKE_CASE_VERB", "description": "Concise factual justification from text"}
  ]
}
3. Allowed entity labels (choose the closest fit): Company, Location, Risk, Product, Person, Regulation, Facility, Consortium, Concept.
4. Every "source" and "target" in "relationships" MUST exactly match an "id" present in "entities".
5. Canonicalize entity IDs in lowercase snake_case (e.g., "aethelgard_semiconductor_corp", "typhoon_kestrel_disruption") so repeated mentions across chunks merge cleanly.`

type ollamaGenerateRequest struct {
	Model   string         `json:"model"`
	System  string         `json:"system"`
	Prompt  string         `json:"prompt"`
	Format  string         `json:"format"`
	Stream  bool           `json:"stream"`
	Options map[string]any `json:"options,omitempty"`
}

type ollamaGenerateResponse struct {
	Response string `json:"response"`
	Done     bool   `json:"done"`
	Error    string `json:"error,omitempty"`
}

// Extract sends a single text chunk to Ollama's /api/generate endpoint and returns a
// validated, normalized ExtractedGraph.
func (o *OllamaExtractor) Extract(ctx context.Context, text string) (ExtractedGraph, error) {
	if strings.TrimSpace(text) == "" {
		return ExtractedGraph{}, errors.New("cannot extract ontology from empty text")
	}

	reqBody := ollamaGenerateRequest{
		Model:  o.Model,
		System: strictExtractionSystemPrompt,
		Prompt: fmt.Sprintf("Extract the entity-relationship ontology from the following text:\n\n%s", text),
		// Ollama's grammar-constrained JSON mode guarantees syntactically valid JSON,
		// while the system prompt enforces our exact entity/relationship schema.
		Format: "json",
		Stream: false,
		Options: map[string]any{
			// Zero temperature maximizes extraction determinism across chunks.
			"temperature": 0.0,
			// Bound output length to prevent runaway JSON whitespace/repetitions on CPU inference.
			"num_predict": 768,
		},
	}

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return ExtractedGraph{}, fmt.Errorf("marshal ollama request: %w", err)
	}

	var lastErr error
	attempts := o.MaxRetries + 1
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			// Exponential backoff before retrying transient HTTP or malformed-JSON responses.
			backoff := time.Duration(attempt*attempt) * 500 * time.Millisecond
			select {
			case <-ctx.Done():
				return ExtractedGraph{}, ctx.Err()
			case <-time.After(backoff):
			}
		}

		graph, err := o.doExtractRequest(ctx, payload)
		if err == nil {
			return graph, nil
		}
		lastErr = err
	}

	return ExtractedGraph{}, fmt.Errorf("ollama extraction failed after %d attempts: %w", attempts, lastErr)
}

func (o *OllamaExtractor) doExtractRequest(ctx context.Context, payload []byte) (ExtractedGraph, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.Endpoint, bytes.NewReader(payload))
	if err != nil {
		return ExtractedGraph{}, fmt.Errorf("create ollama http request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := o.Client.Do(req)
	if err != nil {
		return ExtractedGraph{}, fmt.Errorf("call ollama endpoint %s: %w", o.Endpoint, err)
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return ExtractedGraph{}, fmt.Errorf("read ollama response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ExtractedGraph{}, fmt.Errorf("ollama returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(bodyBytes)))
	}

	var genResp ollamaGenerateResponse
	if err := json.Unmarshal(bodyBytes, &genResp); err != nil {
		return ExtractedGraph{}, fmt.Errorf("unmarshal ollama envelope: %w", err)
	}
	if genResp.Error != "" {
		return ExtractedGraph{}, fmt.Errorf("ollama api error: %s", genResp.Error)
	}

	return parseAndNormalizeGraph(genResp.Response)
}

var nonAlnumRegex = regexp.MustCompile(`[^a-z0-9]+`)
var nonIdentRegex = regexp.MustCompile(`[^A-Za-z0-9_]+`)

// parseAndNormalizeGraph defensively extracts JSON from the LLM output, normalizes
// identifiers, deduplicates entities, and guarantees referential integrity for edges.
func parseAndNormalizeGraph(raw string) (ExtractedGraph, error) {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.TrimPrefix(cleaned, "```json")
	cleaned = strings.TrimPrefix(cleaned, "```")
	cleaned = strings.TrimSuffix(cleaned, "```")
	cleaned = strings.TrimSpace(cleaned)

	// Guard against occasional LLM preambles by slicing from the first '{' to the last '}'.
	startIdx := strings.Index(cleaned, "{")
	endIdx := strings.LastIndex(cleaned, "}")
	if startIdx == -1 || endIdx == -1 || endIdx <= startIdx {
		return ExtractedGraph{}, fmt.Errorf("no JSON object found in LLM output: %q", truncateForLog(raw, 180))
	}
	cleaned = cleaned[startIdx : endIdx+1]

	var parsed ExtractedGraph
	if err := json.Unmarshal([]byte(cleaned), &parsed); err != nil {
		return ExtractedGraph{}, fmt.Errorf("unmarshal extracted ontology JSON: %w (raw=%q)", err, truncateForLog(cleaned, 180))
	}

	entityByID := make(map[string]Entity, len(parsed.Entities))
	idByLowerName := make(map[string]string, len(parsed.Entities))
	orderedIDs := make([]string, 0, len(parsed.Entities))

	for _, ent := range parsed.Entities {
		name := strings.TrimSpace(ent.Name)
		if name == "" {
			name = strings.TrimSpace(ent.ID)
		}
		if name == "" {
			continue
		}

		id := slugifyID(ent.ID)
		if id == "" {
			id = slugifyID(name)
		}
		if id == "" {
			continue
		}

		label := sanitizeLabel(ent.Label)
		normalized := Entity{
			ID:    id,
			Label: label,
			Name:  name,
		}

		if _, exists := entityByID[id]; !exists {
			orderedIDs = append(orderedIDs, id)
			entityByID[id] = normalized
		}
		idByLowerName[strings.ToLower(name)] = id
	}

	// Resolve relationships: LLMs sometimes reference entity names instead of IDs, or emit
	// an endpoint only inside relationships. Resolving by name and synthesizing missing
	// Concept nodes preserves graph connectivity without breaking Neo4j MERGE invariants.
	resolveEndpoint := func(rawRef string) string {
		trimmed := strings.TrimSpace(rawRef)
		if trimmed == "" {
			return ""
		}
		if mapped, ok := idByLowerName[strings.ToLower(trimmed)]; ok {
			return mapped
		}
		slug := slugifyID(trimmed)
		if slug == "" {
			return ""
		}
		if _, ok := entityByID[slug]; !ok {
			entityByID[slug] = Entity{
				ID:    slug,
				Label: "Concept",
				Name:  trimmed,
			}
			orderedIDs = append(orderedIDs, slug)
			idByLowerName[strings.ToLower(trimmed)] = slug
		}
		return slug
	}

	seenEdges := make(map[string]struct{}, len(parsed.Relationships))
	relationships := make([]Relationship, 0, len(parsed.Relationships))
	for _, rel := range parsed.Relationships {
		src := resolveEndpoint(rel.Source)
		tgt := resolveEndpoint(rel.Target)
		if src == "" || tgt == "" || src == tgt {
			continue
		}
		relType := sanitizeRelType(rel.Type)
		edgeKey := src + "|" + relType + "|" + tgt
		if _, dup := seenEdges[edgeKey]; dup {
			continue
		}
		seenEdges[edgeKey] = struct{}{}

		relationships = append(relationships, Relationship{
			Source:      src,
			Target:      tgt,
			Type:        relType,
			Description: strings.TrimSpace(rel.Description),
		})
	}

	entities := make([]Entity, 0, len(orderedIDs))
	for _, id := range orderedIDs {
		entities = append(entities, entityByID[id])
	}

	return ExtractedGraph{
		Entities:      entities,
		Relationships: relationships,
	}, nil
}

func slugifyID(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = nonAlnumRegex.ReplaceAllString(s, "_")
	return strings.Trim(s, "_")
}

// sanitizeLabel guarantees a valid, Cypher-safe PascalCase Neo4j node label.
func sanitizeLabel(label string) string {
	cleaned := nonIdentRegex.ReplaceAllString(strings.TrimSpace(label), "")
	if cleaned == "" {
		return "Concept"
	}
	if cleaned[0] >= '0' && cleaned[0] <= '9' {
		cleaned = "Label_" + cleaned
	}
	return strings.ToUpper(cleaned[:1]) + cleaned[1:]
}

// sanitizeRelType guarantees a valid, Cypher-safe UPPER_SNAKE_CASE relationship type.
func sanitizeRelType(relType string) string {
	cleaned := strings.ToUpper(strings.TrimSpace(relType))
	cleaned = strings.ReplaceAll(cleaned, " ", "_")
	cleaned = strings.ReplaceAll(cleaned, "-", "_")
	cleaned = nonIdentRegex.ReplaceAllString(cleaned, "_")
	cleaned = strings.Trim(cleaned, "_")
	if cleaned == "" {
		return "RELATED_TO"
	}
	if cleaned[0] >= '0' && cleaned[0] <= '9' {
		cleaned = "REL_" + cleaned
	}
	return cleaned
}

func truncateForLog(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
