import { NextResponse } from "next/server";

export const runtime = "nodejs";
export const dynamic = "force-dynamic";

const VOICE_SERVICE_URL = process.env.MULTICA_VOICE_URL ?? "http://127.0.0.1:8765";

export async function GET() {
  try {
    const upstream = await fetch(`${VOICE_SERVICE_URL}/health`, {
      cache: "no-store",
      signal: AbortSignal.timeout(2500),
    });
    if (!upstream.ok) {
      return NextResponse.json({ available: false }, { status: 503 });
    }
    const health = (await upstream.json()) as { model_ready?: boolean; model_loaded?: boolean };
    if (!health.model_ready) {
      return NextResponse.json({ available: false, warming: false }, { status: 503 });
    }
    return NextResponse.json({
      available: true,
      model_loaded: !!health.model_loaded,
      engine: "sherpa-onnx-sensevoice-int8",
    });
  } catch {
    return NextResponse.json({ available: false }, { status: 503 });
  }
}