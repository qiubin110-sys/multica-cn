import { NextRequest, NextResponse } from "next/server";

export const runtime = "nodejs";
export const dynamic = "force-dynamic";

const VOICE_SERVICE_URL = process.env.MULTICA_VOICE_URL ?? "http://127.0.0.1:8765";
const MAX_AUDIO_BYTES = 25 * 1024 * 1024;

export async function POST(request: NextRequest) {
  const audio = await request.arrayBuffer();
  if (audio.byteLength === 0 || audio.byteLength > MAX_AUDIO_BYTES) {
    return NextResponse.json({ error: "invalid_audio" }, { status: 400 });
  }
  const language = request.nextUrl.searchParams.get("lang") ?? "auto";
  try {
    const upstream = await fetch(
      `${VOICE_SERVICE_URL}/transcribe?lang=${encodeURIComponent(language)}`,
      {
        method: "POST",
        headers: { "Content-Type": "audio/wav" },
        body: Buffer.from(audio),
        cache: "no-store",
        signal: AbortSignal.timeout(60000),
      },
    );
    const payload = (await upstream.json().catch(() => ({}))) as {
      text?: string;
      error?: string;
    };
    if (upstream.ok) {
      return NextResponse.json({ text: payload.text ?? "" });
    }
    if (upstream.status === 503 || upstream.status === 404) {
      return NextResponse.json({ error: "voice_service_unavailable" }, { status: 503 });
    }
    return NextResponse.json(
      { error: payload.error ?? "transcription_failed" },
      { status: 502 },
    );
  } catch {
    return NextResponse.json({ error: "voice_service_unavailable" }, { status: 503 });
  }
}