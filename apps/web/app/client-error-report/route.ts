import { NextResponse } from "next/server";

export const dynamic = "force-dynamic";
export const runtime = "nodejs";

/**
 * Diagnostic sink for the web app's top-level error boundary. It writes one
 * compact line to stderr (captured in runtime/logs/web.err.log when started by
 * start-multica.ps1) so crashes that only reproduce in a specific browser can
 * be inspected without DevTools. No cookies, tokens or request bodies are
 * stored beyond the explicitly reported client error fields.
 */
export async function POST(req: Request) {
  try {
    const raw = await req.text();
    const text = raw.slice(0, 16_000);
    let summary = text;
    try {
      const data = JSON.parse(text) as Record<string, unknown>;
      summary = JSON.stringify(data);
    } catch {
      // keep raw text
    }
    console.error(`[client-error] ${new Date().toISOString()} ${summary}`);
  } catch (err) {
    console.error("[client-error] failed to read report", err);
  }
  return new NextResponse(null, { status: 204 });
}