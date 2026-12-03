"use client";

import React, { useCallback, useEffect, useMemo, useRef, useState } from "react";
import dynamic from "next/dynamic";
import {
  Activity,
  AlertTriangle,
  Database,
  FileText,
  Filter,
  GitBranch,
  Layers,
  Maximize2,
  Plus,
  RefreshCw,
  Search,
  Sparkles,
  X,
} from "lucide-react";

// react-force-graph-2d requires browser Canvas APIs; disable SSR in Next.js App Router.
const ForceGraph2D = dynamic(() => import("react-force-graph-2d"), {
  ssr: false,
  loading: () => (
    <div className="flex h-full w-full items-center justify-center text-sm text-slate-400">
      Initializing Force-Directed Graph Canvas...
    </div>
  ),
});

interface GraphNode {
  id: string;
  label: string;
  name: string;
  degree?: number;
  x?: number;
  y?: number;
}

interface GraphLink {
  source: string | GraphNode;
  target: string | GraphNode;
  type: string;
  description?: string;
}

interface GraphPayload {
  nodes: GraphNode[];
  links: GraphLink[];
  stats?: {
    node_count: number;
    link_count: number;
    by_label?: Record<string, number>;
  };
}

interface SearchHit {
  chunk_id: string;
  source_file: string;
  chunk_index: number;
  text: string;
  entities?: string[];
  score: number;
}

const LABEL_COLORS: Record<string, string> = {
  Company: "#38BDF8",     // Sky
  Risk: "#F43F5E",        // Rose
  Location: "#10B981",    // Emerald
  Facility: "#F59E0B",    // Amber
  Product: "#A855F7",     // Violet
  Regulation: "#FB923C",  // Orange
  Consortium: "#2DD4BF",  // Teal
  Person: "#EC4899",      // Pink
  Concept: "#94A3B8",     // Slate
};

function getLabelColor(label: string): string {
  return LABEL_COLORS[label] || "#60A5FA";
}

function resolveEndpointId(endpoint: string | GraphNode): string {
  return typeof endpoint === "string" ? endpoint : endpoint.id;
}

// Local preview dataset shown only on explicit user click if the Go/Neo4j stack isn't running yet.
const SAMPLE_PREVIEW_GRAPH: GraphPayload = {
  nodes: [
    { id: "aethelgard_semiconductor_corp", label: "Company", name: "Aethelgard Semiconductor Corp.", degree: 5 },
    { id: "typhoon_kestrel_disruption", label: "Risk", name: "Typhoon Kestrel Fab Shutdown", degree: 3 },
    { id: "hsinchu_taiwan", label: "Location", name: "Hsinchu, Taiwan", degree: 2 },
    { id: "fab_14", label: "Facility", name: "Fab 14", degree: 2 },
    { id: "helios_specialty_materials", label: "Company", name: "Helios Specialty Materials GmbH", degree: 3 },
    { id: "neuralcore_x9", label: "Product", name: "NeuralCore X9 SoC", degree: 3 },
    { id: "apex_robotics_inc", label: "Company", name: "Apex Robotics Inc.", degree: 5 },
    { id: "valkyrie_automotive", label: "Company", name: "Valkyrie Automotive Systems", degree: 4 },
    { id: "borealis_foundry_ltd", label: "Company", name: "Borealis Foundry Ltd.", degree: 4 },
    { id: "inventory_shortfall_risk", label: "Risk", name: "22-Day Buffer Depletion Risk", degree: 2 },
    { id: "eu_dual_use_regulations", label: "Regulation", name: "EU Dual-Use Export Control", degree: 2 },
    { id: "red_sea_transit_delay", label: "Risk", name: "14-Day Maritime Transit Delay", degree: 2 },
    { id: "selenite_mining_co", label: "Company", name: "Selenite Mining Co.", degree: 2 },
    { id: "gallium_nitride_spof", label: "Risk", name: "Gallium Nitride SPOF Risk", degree: 2 },
    { id: "silicon_resilience_consortium", label: "Consortium", name: "Silicon Resilience Consortium", degree: 3 },
  ],
  links: [
    { source: "aethelgard_semiconductor_corp", target: "hsinchu_taiwan", type: "HEADQUARTERED_IN", description: "Corporate HQ in Hsinchu, Taiwan." },
    { source: "aethelgard_semiconductor_corp", target: "fab_14", type: "OPERATES", description: "Operates tier-1 wafer facility Fab 14." },
    { source: "typhoon_kestrel_disruption", target: "fab_14", type: "DISRUPTED", description: "Forced emergency shutdowns at Fab 14 during Q3." },
    { source: "helios_specialty_materials", target: "aethelgard_semiconductor_corp", type: "SUPPLIES_CHEMICALS", description: "Primary lithography chemical vendor." },
    { source: "aethelgard_semiconductor_corp", target: "neuralcore_x9", type: "MANUFACTURES", description: "Produces custom NeuralCore X9 SoC." },
    { source: "neuralcore_x9", target: "apex_robotics_inc", type: "SHIPPED_TO", description: "Core compute module for Apex Robotics assembly lines." },
    { source: "neuralcore_x9", target: "valkyrie_automotive", type: "SHIPPED_TO", description: "Embedded SoC for Valkyrie vehicle platforms." },
    { source: "apex_robotics_inc", target: "inventory_shortfall_risk", type: "EXPERIENCED_RISK", description: "Reported 22-day buffer depletion at Austin Gigaplant." },
    { source: "apex_robotics_inc", target: "borealis_foundry_ltd", type: "DUAL_SOURCES_FROM", description: "Activated emergency dual-sourcing protocols in Dresden." },
    { source: "valkyrie_automotive", target: "borealis_foundry_ltd", type: "PARTNERS_WITH", description: "Signed strategic supply agreement to mitigate concentration risk." },
    { source: "eu_dual_use_regulations", target: "helios_specialty_materials", type: "RESTRICTS", description: "Affects precision silicon-carbide substrate exports." },
    { source: "valkyrie_automotive", target: "red_sea_transit_delay", type: "EXPOSED_TO", description: "14-day container corridor rerouting delay." },
    { source: "selenite_mining_co", target: "gallium_nitride_spof", type: "SOURCE_OF_RISK", description: "Exclusive gallium nitride precursor supply threatened by labor strikes." },
    { source: "aethelgard_semiconductor_corp", target: "silicon_resilience_consortium", type: "CO_FOUNDED", description: "Co-funds strategic buffer stockpiles." },
    { source: "borealis_foundry_ltd", target: "silicon_resilience_consortium", type: "CO_FOUNDED", description: "Consortium member reducing revenue-at-risk by $410M." },
    { source: "apex_robotics_inc", target: "silicon_resilience_consortium", type: "CO_FOUNDED", description: "Co-funds Austin and Rotterdam buffer stockpiles." },
  ],
};

export default function GraphDashboardPage() {
  const containerRef = useRef<HTMLDivElement | null>(null);
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  const fgRef = useRef<any>(null);

  const [dimensions, setDimensions] = useState({ width: 960, height: 640 });
  const [rawGraph, setRawGraph] = useState<GraphPayload>({ nodes: [], links: [] });
  const [loading, setLoading] = useState(true);
  const [backendError, setBackendError] = useState<string | null>(null);
  const [isPreviewMode, setIsPreviewMode] = useState(false);

  const [searchQuery, setSearchQuery] = useState("");
  const [activeLabels, setActiveLabels] = useState<Set<string>>(new Set());
  const [selectedNode, setSelectedNode] = useState<GraphNode | null>(null);
  const [esHits, setEsHits] = useState<SearchHit[]>([]);
  const [esLoading, setEsLoading] = useState(false);

  const [showIngestModal, setShowIngestModal] = useState(false);
  const [ingestSource, setIngestSource] = useState("live_intelligence_note.txt");
  const [ingestText, setIngestText] = useState("");
  const [ingesting, setIngesting] = useState(false);
  const [ingestMessage, setIngestMessage] = useState<string | null>(null);

  // Measure the graph viewport container responsively.
  useEffect(() => {
    const updateSize = () => {
      if (!containerRef.current) return;
      const rect = containerRef.current.getBoundingClientRect();
      setDimensions({
        width: Math.max(320, Math.floor(rect.width)),
        height: Math.max(420, Math.floor(rect.height)),
      });
    };
    updateSize();
    window.addEventListener("resize", updateSize);
    return () => window.removeEventListener("resize", updateSize);
  }, []);

  const fetchGraph = useCallback(async () => {
    setLoading(true);
    setBackendError(null);
    setIsPreviewMode(false);
    try {
      const res = await fetch("/api/graph", { cache: "no-store" });
      const data = await res.json();
      if (!res.ok) {
        throw new Error(data.error || `HTTP ${res.status}`);
      }
      setRawGraph({
        nodes: Array.isArray(data.nodes) ? data.nodes : [],
        links: Array.isArray(data.links) ? data.links : [],
        stats: data.stats,
      });
    } catch (err) {
      setBackendError(err instanceof Error ? err.message : "Failed to fetch graph");
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    fetchGraph();
  }, [fetchGraph]);

  // Query Elasticsearch chunks when searchQuery changes (debounced).
  useEffect(() => {
    const q = searchQuery.trim();
    if (!q || isPreviewMode) {
      setEsHits([]);
      return;
    }
    const timer = setTimeout(async () => {
      setEsLoading(true);
      try {
        const res = await fetch(`/api/search?q=${encodeURIComponent(q)}&limit=5`);
        if (res.ok) {
          const data = await res.json();
          setEsHits(Array.isArray(data.hits) ? data.hits : []);
        }
      } catch {
        // Non-fatal if ES is unavailable while filtering graph nodes locally.
      } finally {
        setEsLoading(false);
      }
    }, 300);
    return () => clearTimeout(timer);
  }, [searchQuery, isPreviewMode]);

  const allLabels = useMemo(() => {
    const counts = new Map<string, number>();
    for (const n of rawGraph.nodes) {
      counts.set(n.label, (counts.get(n.label) || 0) + 1);
    }
    return Array.from(counts.entries()).sort((a, b) => b[1] - a[1]);
  }, [rawGraph.nodes]);

  // Filter visible nodes & links based on the top search bar and label filter chips.
  const filteredGraph = useMemo(() => {
    const q = searchQuery.trim().toLowerCase();
    const hasLabelFilter = activeLabels.size > 0;

    const visibleNodes = rawGraph.nodes.filter((node) => {
      const matchesLabel = !hasLabelFilter || activeLabels.has(node.label);
      const matchesQuery =
        !q ||
        node.name.toLowerCase().includes(q) ||
        node.id.toLowerCase().includes(q) ||
        node.label.toLowerCase().includes(q);
      return matchesLabel && matchesQuery;
    });

    const visibleIds = new Set(visibleNodes.map((n) => n.id));
    const visibleLinks = rawGraph.links.filter((link) => {
      const src = resolveEndpointId(link.source);
      const tgt = resolveEndpointId(link.target);
      return visibleIds.has(src) && visibleIds.has(tgt);
    });

    return {
      nodes: visibleNodes.map((n) => ({ ...n })),
      links: visibleLinks.map((l) => ({
        ...l,
        source: resolveEndpointId(l.source),
        target: resolveEndpointId(l.target),
      })),
    };
  }, [rawGraph, searchQuery, activeLabels]);

  const selectedConnections = useMemo(() => {
    if (!selectedNode) return [];
    return rawGraph.links
      .filter((l) => {
        const src = resolveEndpointId(l.source);
        const tgt = resolveEndpointId(l.target);
        return src === selectedNode.id || tgt === selectedNode.id;
      })
      .map((l) => {
        const src = resolveEndpointId(l.source);
        const tgt = resolveEndpointId(l.target);
        const isOutbound = src === selectedNode.id;
        const peerId = isOutbound ? tgt : src;
        const peer = rawGraph.nodes.find((n) => n.id === peerId);
        return {
          direction: isOutbound ? "OUT" : "IN",
          type: l.type,
          description: l.description,
          peerName: peer?.name || peerId,
          peerLabel: peer?.label || "Concept",
          peerId,
        };
      });
  }, [selectedNode, rawGraph]);

  const toggleLabel = (label: string) => {
    setActiveLabels((prev) => {
      const next = new Set(prev);
      if (next.has(label)) {
        next.delete(label);
      } else {
        next.add(label);
      }
      return next;
    });
  };

  const handleLoadPreview = () => {
    setRawGraph(SAMPLE_PREVIEW_GRAPH);
    setBackendError(null);
    setIsPreviewMode(true);
    setSelectedNode(null);
  };

  const handleZoomToFit = () => {
    if (fgRef.current && typeof fgRef.current.zoomToFit === "function") {
      fgRef.current.zoomToFit(450, 60);
    }
  };

  const handleIngestSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!ingestText.trim()) return;
    setIngesting(true);
    setIngestMessage(null);
    try {
      const res = await fetch("/api/ingest", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ source: ingestSource, text: ingestText }),
      });
      const data = await res.json();
      if (!res.ok) {
        throw new Error(data.error || `HTTP ${res.status}`);
      }
      setIngestMessage(
        `Committed ${data.chunks_succeeded} chunk(s): ${data.entities_upserted} entities, ${data.edges_upserted} edges.`
      );
      setIngestText("");
      await fetchGraph();
    } catch (err) {
      setIngestMessage(err instanceof Error ? err.message : "Ingestion failed");
    } finally {
      setIngesting(false);
    }
  };

  return (
    <div className="flex h-screen flex-col bg-obsidian-950 text-slate-100">
      {/* Top Enterprise Command Header */}
      <header className="flex flex-wrap items-center justify-between gap-4 border-b border-slate-800/80 bg-obsidian-900/90 px-5 py-3 backdrop-blur">
        <div className="flex items-center gap-3">
          <div className="flex h-9 w-9 items-center justify-center rounded-lg border border-sky-500/30 bg-sky-500/10 text-sky-400">
            <GitBranch className="h-5 w-5" />
          </div>
          <div>
            <div className="flex items-center gap-2">
              <h1 className="text-sm font-semibold tracking-wide text-slate-100">
                GRAPHRAG ENGINE
              </h1>
              <span className="rounded border border-slate-700 bg-obsidian-800 px-1.5 py-0.5 font-mono text-[10px] uppercase text-sky-400">
                Neo4j + ES8 + Llama3
              </span>
              {isPreviewMode && (
                <span className="rounded border border-amber-500/40 bg-amber-500/10 px-1.5 py-0.5 font-mono text-[10px] uppercase text-amber-300">
                  Preview Dataset
                </span>
              )}
            </div>
            <p className="text-xs text-slate-400">
              Enterprise Ontology Extraction &amp; Dual-Database Knowledge Explorer
            </p>
          </div>
        </div>

        {/* Top Search Bar (filters visible nodes & queries Elasticsearch) */}
        <div className="relative flex-1 max-w-xl min-w-[260px]">
          <Search className="pointer-events-none absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-slate-400" />
          <input
            type="text"
            value={searchQuery}
            onChange={(e) => setSearchQuery(e.target.value)}
            placeholder="Filter ontology nodes by name, ID, or label (e.g. Risk, Aethelgard, Borealis)..."
            className="w-full rounded-lg border border-slate-700/80 bg-obsidian-950 py-2 pl-9 pr-9 text-sm text-slate-100 placeholder-slate-500 transition focus:border-sky-500 focus:outline-none focus:ring-1 focus:ring-sky-500/40"
          />
          {searchQuery && (
            <button
              onClick={() => setSearchQuery("")}
              className="absolute right-2.5 top-1/2 -translate-y-1/2 text-slate-400 hover:text-slate-200"
              aria-label="Clear search"
            >
              <X className="h-4 w-4" />
            </button>
          )}
        </div>

        {/* Telemetry & Actions */}
        <div className="flex items-center gap-2.5">
          <div className="hidden items-center gap-3 rounded-lg border border-slate-800 bg-obsidian-950 px-3 py-1.5 font-mono text-xs text-slate-300 xl:flex">
            <span className="flex items-center gap-1.5">
              <span
                className={`h-2 w-2 rounded-full ${
                  backendError ? "bg-rose-500" : isPreviewMode ? "bg-amber-400" : "bg-emerald-400"
                }`}
              />
              {backendError ? "Offline" : isPreviewMode ? "Preview" : "Connected"}
            </span>
            <span className="text-slate-600">|</span>
            <span>{filteredGraph.nodes.length} Nodes</span>
            <span className="text-slate-600">|</span>
            <span>{filteredGraph.links.length} Edges</span>
          </div>

          <button
            onClick={() => setShowIngestModal(true)}
            className="inline-flex items-center gap-1.5 rounded-lg border border-sky-500/40 bg-sky-500/15 px-3 py-1.5 text-xs font-medium text-sky-300 transition hover:bg-sky-500/25"
          >
            <Plus className="h-3.5 w-3.5" />
            Ingest Text
          </button>

          <button
            onClick={handleZoomToFit}
            className="inline-flex items-center gap-1.5 rounded-lg border border-slate-700 bg-obsidian-800 px-2.5 py-1.5 text-xs font-medium text-slate-200 transition hover:border-slate-600 hover:bg-obsidian-700"
            title="Fit graph to screen"
          >
            <Maximize2 className="h-3.5 w-3.5" />
          </button>

          <button
            onClick={fetchGraph}
            disabled={loading}
            className="inline-flex items-center gap-1.5 rounded-lg border border-slate-700 bg-obsidian-800 px-3 py-1.5 text-xs font-medium text-slate-200 transition hover:border-slate-600 hover:bg-obsidian-700 disabled:opacity-50"
          >
            <RefreshCw className={`h-3.5 w-3.5 ${loading ? "animate-spin" : ""}`} />
            Refresh
          </button>
        </div>
      </header>

      {/* Ontology Label Filter Strip */}
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-slate-800/70 bg-obsidian-900/50 px-5 py-2">
        <div className="flex flex-wrap items-center gap-2">
          <span className="flex items-center gap-1 text-xs font-medium text-slate-400">
            <Filter className="h-3.5 w-3.5" />
            Ontology Labels:
          </span>
          {allLabels.length === 0 ? (
            <span className="text-xs text-slate-500">No labels loaded</span>
          ) : (
            allLabels.map(([label, count]) => {
              const active = activeLabels.has(label);
              const color = getLabelColor(label);
              return (
                <button
                  key={label}
                  onClick={() => toggleLabel(label)}
                  className={`inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-xs font-medium transition ${
                    active
                      ? "border-sky-400/70 bg-sky-500/15 text-slate-100"
                      : "border-slate-700/80 bg-obsidian-950/70 text-slate-300 hover:border-slate-600"
                  }`}
                >
                  <span
                    className="h-2 w-2 rounded-full"
                    style={{ backgroundColor: color }}
                  />
                  <span>{label}</span>
                  <span className="font-mono text-[10px] text-slate-400">{count}</span>
                </button>
              );
            })
          )}
          {activeLabels.size > 0 && (
            <button
              onClick={() => setActiveLabels(new Set())}
              className="text-xs text-sky-400 hover:text-sky-300"
            >
              Reset filters
            </button>
          )}
        </div>

        <div className="flex items-center gap-3 text-[11px] text-slate-400">
          <span className="flex items-center gap-1">
            <Database className="h-3 w-3 text-emerald-400" />
            Neo4j MERGE Graph
          </span>
          <span className="flex items-center gap-1">
            <Layers className="h-3 w-3 text-sky-400" />
            ES8 Provenance Chunks
          </span>
        </div>
      </div>

      {/* Main Split Workspace: Force Graph Canvas + Inspector Drawer */}
      <div className="flex flex-1 overflow-hidden">
        <main ref={containerRef} className="relative flex-1 bg-obsidian-950">
          {backendError && (
            <div className="absolute left-4 right-4 top-4 z-20 flex flex-wrap items-center justify-between gap-3 rounded-xl border border-rose-500/40 bg-rose-950/70 px-4 py-3 text-xs text-rose-200 backdrop-blur">
              <div className="flex items-center gap-2.5">
                <AlertTriangle className="h-4 w-4 shrink-0 text-rose-400" />
                <div>
                  <p className="font-semibold">Go Backend / Neo4j Unavailable</p>
                  <p className="text-rose-300/90">{backendError}</p>
                </div>
              </div>
              <div className="flex items-center gap-2">
                <button
                  onClick={handleLoadPreview}
                  className="rounded-lg border border-amber-400/40 bg-amber-500/15 px-3 py-1.5 font-medium text-amber-200 hover:bg-amber-500/25"
                >
                  Load Supply-Chain Preview
                </button>
                <button
                  onClick={fetchGraph}
                  className="rounded-lg border border-rose-400/40 bg-rose-500/20 px-3 py-1.5 font-medium text-rose-100 hover:bg-rose-500/30"
                >
                  Retry
                </button>
              </div>
            </div>
          )}

          {!loading && !backendError && rawGraph.nodes.length === 0 && (
            <div className="absolute inset-0 z-10 flex flex-col items-center justify-center p-6 text-center">
              <Sparkles className="mb-3 h-8 w-8 text-sky-400" />
              <h2 className="text-base font-semibold text-slate-200">
                Knowledge Graph is Currently Empty
              </h2>
              <p className="mt-1 max-w-md text-xs text-slate-400">
                Run the Go ingester against <code className="text-sky-300">data/sample_report.txt</code>{" "}
                or click <strong>Ingest Text</strong> above to extract entities via Llama 3.
              </p>
              <button
                onClick={handleLoadPreview}
                className="mt-4 rounded-lg border border-slate-700 bg-obsidian-800 px-3.5 py-2 text-xs font-medium text-slate-200 hover:bg-obsidian-700"
              >
                Preview Sample Supply-Chain Graph
              </button>
            </div>
          )}

          <ForceGraph2D
            ref={fgRef}
            width={dimensions.width}
            height={dimensions.height}
            graphData={filteredGraph}
            backgroundColor="#060911"
            nodeRelSize={6}
            linkDirectionalArrowLength={4.5}
            linkDirectionalArrowRelPos={1}
            linkColor={() => "rgba(100, 116, 139, 0.45)"}
            linkWidth={(link: object) => {
              const l = link as GraphLink;
              if (!selectedNode) return 1.2;
              const src = resolveEndpointId(l.source);
              const tgt = resolveEndpointId(l.target);
              return src === selectedNode.id || tgt === selectedNode.id ? 2.4 : 0.8;
            }}
            linkCanvasObjectMode={() => "after"}
            linkCanvasObject={(link: object, ctx: CanvasRenderingContext2D, globalScale: number) => {
              if (globalScale < 1.35) return;
              const l = link as {
                source: { x?: number; y?: number };
                target: { x?: number; y?: number };
                type?: string;
              };
              if (
                l.source?.x === undefined ||
                l.source?.y === undefined ||
                l.target?.x === undefined ||
                l.target?.y === undefined ||
                !l.type
              ) {
                return;
              }
              const midX = (l.source.x + l.target.x) / 2;
              const midY = (l.source.y + l.target.y) / 2;
              const fontSize = Math.max(3.2, 9 / globalScale);
              ctx.font = `${fontSize}px JetBrains Mono, monospace`;
              ctx.fillStyle = "rgba(148, 163, 184, 0.8)";
              ctx.textAlign = "center";
              ctx.textBaseline = "middle";
              ctx.fillText(l.type, midX, midY);
            }}
            nodeCanvasObject={(node: object, ctx: CanvasRenderingContext2D, globalScale: number) => {
              const n = node as GraphNode;
              if (n.x === undefined || n.y === undefined) return;
              const color = getLabelColor(n.label);
              const isSelected = selectedNode?.id === n.id;
              const radius = Math.min(11, 4.8 + (n.degree || 1) * 0.65);

              // Outer highlight ring for selected node
              if (isSelected) {
                ctx.beginPath();
                ctx.arc(n.x, n.y, radius + 3.5, 0, 2 * Math.PI, false);
                ctx.fillStyle = "rgba(56, 189, 248, 0.25)";
                ctx.fill();
              }

              // Core entity node
              ctx.beginPath();
              ctx.arc(n.x, n.y, radius, 0, 2 * Math.PI, false);
              ctx.fillStyle = color;
              ctx.fill();
              ctx.lineWidth = isSelected ? 1.8 / globalScale : 0.9 / globalScale;
              ctx.strokeStyle = isSelected ? "#F8FAFC" : "#0B111E";
              ctx.stroke();

              // Draw readable entity label
              const fontSize = Math.max(3.5, 11.5 / globalScale);
              ctx.font = `500 ${fontSize}px Inter, system-ui, sans-serif`;
              ctx.textAlign = "center";
              ctx.textBaseline = "top";
              ctx.fillStyle = isSelected ? "#F8FAFC" : "#CBD5E1";
              ctx.fillText(n.name, n.x, n.y + radius + 2.5);
            }}
            onNodeClick={(node: object) => {
              const n = node as GraphNode;
              setSelectedNode(n);
              if (fgRef.current && n.x !== undefined && n.y !== undefined) {
                fgRef.current.centerAt(n.x, n.y, 450);
              }
            }}
            onBackgroundClick={() => setSelectedNode(null)}
          />
        </main>

        {/* Right Telemetry & Provenance Inspector */}
        <aside className="flex w-80 shrink-0 flex-col border-l border-slate-800/80 bg-obsidian-900/90 lg:w-96">
          <div className="border-b border-slate-800 px-4 py-3">
            <h2 className="flex items-center gap-2 text-xs font-semibold uppercase tracking-wider text-slate-300">
              <Activity className="h-3.5 w-3.5 text-sky-400" />
              Ontology Inspector
            </h2>
          </div>

          <div className="flex-1 overflow-y-auto p-4 space-y-5">
            {selectedNode ? (
              <div className="space-y-4">
                <div className="rounded-xl border border-slate-700/80 bg-obsidian-950 p-3.5">
                  <div className="flex items-center justify-between gap-2">
                    <span
                      className="inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 text-[11px] font-semibold"
                      style={{
                        backgroundColor: `${getLabelColor(selectedNode.label)}20`,
                        color: getLabelColor(selectedNode.label),
                      }}
                    >
                      <span
                        className="h-1.5 w-1.5 rounded-full"
                        style={{ backgroundColor: getLabelColor(selectedNode.label) }}
                      />
                      {selectedNode.label}
                    </span>
                    <button
                      onClick={() => setSelectedNode(null)}
                      className="text-xs text-slate-400 hover:text-slate-200"
                    >
                      Clear
                    </button>
                  </div>
                  <h3 className="mt-2 text-sm font-semibold text-slate-100">
                    {selectedNode.name}
                  </h3>
                  <p className="mt-1 font-mono text-[11px] text-slate-400">
                    id: {selectedNode.id}
                  </p>
                </div>

                <div>
                  <h4 className="mb-2 text-xs font-semibold uppercase tracking-wider text-slate-400">
                    Connected Relationships ({selectedConnections.length})
                  </h4>
                  <div className="space-y-2">
                    {selectedConnections.map((conn, idx) => (
                      <div
                        key={`${conn.peerId}-${conn.type}-${idx}`}
                        className="rounded-lg border border-slate-800 bg-obsidian-950/70 p-2.5 text-xs"
                      >
                        <div className="flex items-center justify-between gap-2">
                          <span className="font-mono text-[10px] font-semibold text-sky-400">
                            {conn.direction === "OUT" ? "→" : "←"} {conn.type}
                          </span>
                          <span
                            className="font-mono text-[10px]"
                            style={{ color: getLabelColor(conn.peerLabel) }}
                          >
                            {conn.peerLabel}
                          </span>
                        </div>
                        <p className="mt-1 font-medium text-slate-200">{conn.peerName}</p>
                        {conn.description && (
                          <p className="mt-1 text-[11px] leading-relaxed text-slate-400">
                            {conn.description}
                          </p>
                        )}
                      </div>
                    ))}
                  </div>
                </div>
              </div>
            ) : (
              <div className="rounded-xl border border-dashed border-slate-800 bg-obsidian-950/40 p-4 text-xs text-slate-400">
                Click any entity node in the force-directed graph to inspect its canonical ID,
                ontology label, and directional Neo4j relationships.
              </div>
            )}

            {/* Elasticsearch Provenance Hits */}
            <div className="border-t border-slate-800 pt-4">
              <div className="mb-2 flex items-center justify-between">
                <h4 className="flex items-center gap-1.5 text-xs font-semibold uppercase tracking-wider text-slate-400">
                  <FileText className="h-3.5 w-3.5 text-emerald-400" />
                  Elasticsearch Chunks
                </h4>
                {esLoading && (
                  <span className="font-mono text-[10px] text-sky-400">Querying ES8...</span>
                )}
              </div>

              {!searchQuery.trim() ? (
                <p className="text-xs text-slate-500">
                  Type in the top search bar to simultaneously filter graph nodes and retrieve
                  BM25-ranked provenance chunks from Elasticsearch 8.x.
                </p>
              ) : esHits.length === 0 ? (
                <p className="text-xs text-slate-500">
                  {isPreviewMode
                    ? "Elasticsearch chunk search is disabled in offline preview mode."
                    : "No matching text chunks returned from Elasticsearch."}
                </p>
              ) : (
                <div className="space-y-2.5">
                  {esHits.map((hit) => (
                    <div
                      key={hit.chunk_id}
                      className="rounded-lg border border-slate-800 bg-obsidian-950 p-3 text-xs"
                    >
                      <div className="flex items-center justify-between font-mono text-[10px] text-slate-400">
                        <span className="truncate text-emerald-400">{hit.source_file}</span>
                        <span>score {hit.score.toFixed(2)}</span>
                      </div>
                      <p className="mt-1.5 line-clamp-4 leading-relaxed text-slate-300">
                        {hit.text}
                      </p>
                    </div>
                  ))}
                </div>
              )}
            </div>
          </div>
        </aside>
      </div>

      {/* On-Demand Text Ingestion Modal */}
      {showIngestModal && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm">
          <div className="w-full max-w-lg rounded-2xl border border-slate-700 bg-obsidian-900 p-5 shadow-2xl">
            <div className="flex items-center justify-between">
              <h3 className="text-sm font-semibold text-slate-100">
                Ingest Unstructured Intelligence Text
              </h3>
              <button
                onClick={() => setShowIngestModal(false)}
                className="text-slate-400 hover:text-slate-200"
              >
                <X className="h-4 w-4" />
              </button>
            </div>
            <p className="mt-1 text-xs text-slate-400">
              Text is chunked concurrently in Go, extracted via Llama 3 (Ollama), and merged into
              Neo4j + Elasticsearch.
            </p>
            <form onSubmit={handleIngestSubmit} className="mt-4 space-y-3">
              <div>
                <label className="mb-1 block text-xs font-medium text-slate-300">
                  Source Identifier
                </label>
                <input
                  type="text"
                  value={ingestSource}
                  onChange={(e) => setIngestSource(e.target.value)}
                  className="w-full rounded-lg border border-slate-700 bg-obsidian-950 px-3 py-2 text-xs text-slate-100 focus:border-sky-500 focus:outline-none"
                />
              </div>
              <div>
                <label className="mb-1 block text-xs font-medium text-slate-300">
                  Unstructured Text
                </label>
                <textarea
                  rows={5}
                  value={ingestText}
                  onChange={(e) => setIngestText(e.target.value)}
                  placeholder="Paste supply chain, incident, or geopolitical intelligence text..."
                  className="w-full rounded-lg border border-slate-700 bg-obsidian-950 px-3 py-2 text-xs text-slate-100 focus:border-sky-500 focus:outline-none"
                />
              </div>
              {ingestMessage && (
                <p className="rounded-lg border border-slate-700 bg-obsidian-950 px-3 py-2 font-mono text-[11px] text-sky-300">
                  {ingestMessage}
                </p>
              )}
              <div className="flex justify-end gap-2 pt-2">
                <button
                  type="button"
                  onClick={() => setShowIngestModal(false)}
                  className="rounded-lg border border-slate-700 px-3 py-1.5 text-xs text-slate-300 hover:bg-obsidian-800"
                >
                  Close
                </button>
                <button
                  type="submit"
                  disabled={ingesting || !ingestText.trim()}
                  className="rounded-lg bg-sky-500 px-4 py-1.5 text-xs font-semibold text-slate-950 hover:bg-sky-400 disabled:opacity-50"
                >
                  {ingesting ? "Extracting via Llama 3..." : "Run Extraction"}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}
    </div>
  );
}
