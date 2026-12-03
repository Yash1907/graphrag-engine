import { NextRequest, NextResponse } from "next/server";

const BACKEND_URL = process.env.BACKEND_URL || "http://localhost:8080";

/**
 * Proxies GET /api/search?q=... -> Go backend GET /search (Elasticsearch 8.x).
 */
export async function GET(req: NextRequest) {
  const q = req.nextUrl.searchParams.get("q") || "";
  const limit = req.nextUrl.searchParams.get("limit") || "8";

  try {
    const upstream = await fetch(
      `${BACKEND_URL}/search?q=${encodeURIComponent(q)}&limit=${encodeURIComponent(limit)}`,
      {
        cache: "no-store",
        signal: AbortSignal.timeout(8000),
      }
    );
    const data = await upstream.json();
    return NextResponse.json(data, { status: upstream.status });
  } catch (err) {
    const message = err instanceof Error ? err.message : "Search backend unreachable";
    return NextResponse.json({ error: message, hits: [] }, { status: 502 });
  }
}
