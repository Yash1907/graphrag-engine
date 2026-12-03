import { NextResponse } from "next/server";

const BACKEND_URL = process.env.BACKEND_URL || "http://localhost:8080";

/**
 * Proxies GET /api/graph -> Go backend GET /graph.
 * Keeping the proxy in Next.js App Router avoids CORS complexity in production
 * deployments where the Go service runs on an internal Docker/VPC network.
 */
export async function GET() {
  try {
    const upstream = await fetch(`${BACKEND_URL}/graph`, {
      cache: "no-store",
      signal: AbortSignal.timeout(8000),
    });

    const data = await upstream.json();
    return NextResponse.json(data, { status: upstream.status });
  } catch (err) {
    const message = err instanceof Error ? err.message : "Backend unreachable";
    return NextResponse.json(
      {
        error: `Unable to reach GraphRAG Go backend at ${BACKEND_URL}: ${message}`,
        nodes: [],
        links: [],
      },
      { status: 502 }
    );
  }
}
