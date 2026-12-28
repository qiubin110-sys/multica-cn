import { useCallback, useEffect, useRef, useState } from "react";
import { localVoiceAPI } from "../platform/local-voice";

export type WebVoiceNotice =
  | "permission_denied"
  | "no_microphone"
  | "microphone_failed"
  | "no_speech"
  | "transcription_failed"
  | "unavailable";

export interface WebVoiceState {
  /** A local speech service and browser recording APIs are available. */
  available: boolean;
  /** Microphone is currently recording; clicking again stops and transcribes. */
  active: boolean;
  /** Waiting for permission or transcribing. */
  busy: boolean;
  /** Last user-visible error; cleared on the next attempt. */
  notice: WebVoiceNotice | null;
  disabled: boolean;
  toggle: () => void;
}

export interface WebVoiceOptions {
  insert: (text: string) => boolean;
  scope?: string;
  hidden?: boolean;
  disabled?: boolean;
}

const TARGET_SAMPLE_RATE = 16000;
const MAX_RECORDING_MS = 60_000;
const HEALTH_TTL_MS = 5_000;

let healthPromise: Promise<boolean> | null = null;
let healthCheckedAt = 0;

function resetHealthCache() {
  healthPromise = null;
  healthCheckedAt = 0;
}

export function resetWebVoiceProbeCache() {
  resetHealthCache();
}

export function probeLocalWebVoice(): Promise<boolean> {
  const now = Date.now();
  if (!healthPromise || now - healthCheckedAt > HEALTH_TTL_MS) {
    healthCheckedAt = now;
    healthPromise = fetch("/api/local-voice/health", {
      cache: "no-store",
      credentials: "same-origin",
    })
      .then((response) => response.ok)
      .catch(() => false);
  }
  return healthPromise;
}

function browserCanRecord(): boolean {
  if (typeof window === "undefined") return false;
  return (
    typeof navigator.mediaDevices?.getUserMedia === "function" &&
    typeof MediaRecorder !== "undefined" &&
    typeof AudioContext !== "undefined" &&
    typeof OfflineAudioContext !== "undefined"
  );
}

function writeAscii(view: DataView, offset: number, value: string) {
  for (let i = 0; i < value.length; i += 1) view.setUint8(offset + i, value.charCodeAt(i));
}

function encodePcm16Wav(samples: Float32Array): Blob {
  const buffer = new ArrayBuffer(44 + samples.length * 2);
  const view = new DataView(buffer);
  writeAscii(view, 0, "RIFF");
  view.setUint32(4, 36 + samples.length * 2, true);
  writeAscii(view, 8, "WAVE");
  writeAscii(view, 12, "fmt ");
  view.setUint32(16, 16, true);
  view.setUint16(20, 1, true);
  view.setUint16(22, 1, true);
  view.setUint32(24, TARGET_SAMPLE_RATE, true);
  view.setUint32(28, TARGET_SAMPLE_RATE * 2, true);
  view.setUint16(32, 2, true);
  view.setUint16(34, 16, true);
  writeAscii(view, 36, "data");
  view.setUint32(40, samples.length * 2, true);
  for (let i = 0; i < samples.length; i += 1) {
    const sample = Math.max(-1, Math.min(1, samples[i] ?? 0));
    view.setInt16(44 + i * 2, sample < 0 ? sample * 0x8000 : sample * 0x7fff, true);
  }
  return new Blob([buffer], { type: "audio/wav" });
}

async function blobToWav(blob: Blob): Promise<Blob> {
  const encoded = await blob.arrayBuffer();
  const context = new AudioContext();
  let decoded: AudioBuffer;
  try {
    decoded = await context.decodeAudioData(encoded.slice(0));
  } finally {
    await context.close().catch(() => undefined);
  }
  const frames = Math.max(1, Math.ceil(decoded.duration * TARGET_SAMPLE_RATE));
  const offline = new OfflineAudioContext(1, frames, TARGET_SAMPLE_RATE);
  const source = offline.createBufferSource();
  source.buffer = decoded;
  source.connect(offline.destination);
  source.start();
  const rendered = await offline.startRendering();
  return encodePcm16Wav(rendered.getChannelData(0));
}

function speechLanguage(): string {
  const language = (typeof navigator !== "undefined" ? navigator.language : "zh-CN") || "zh-CN";
  const prefix = language.toLowerCase().split("-")[0] ?? "";
  if (["zh", "en", "ja", "ko", "yue"].includes(prefix)) return prefix;
  return "auto";
}

export function useWebVoice({
  insert,
  scope,
  hidden = false,
  disabled = false,
}: WebVoiceOptions): WebVoiceState {
  const [available, setAvailable] = useState(false);
  const [active, setActive] = useState(false);
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState<WebVoiceNotice | null>(null);

  const callbacks = useRef({ insert });
  callbacks.current = { insert };
  const recorderRef = useRef<MediaRecorder | null>(null);
  const streamRef = useRef<MediaStream | null>(null);
  const chunksRef = useRef<Blob[]>([]);
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const generationRef = useRef(0);
  const activeRef = useRef(false);
  const busyRef = useRef(false);
  const hiddenRef = useRef(hidden);
  const disabledRef = useRef(disabled);
  hiddenRef.current = hidden;
  disabledRef.current = disabled;

  useEffect(() => {
    if (localVoiceAPI() || !browserCanRecord()) return;
    let cancelled = false;
    void probeLocalWebVoice().then((ok) => {
      if (!cancelled) setAvailable(ok);
    });
    return () => {
      cancelled = true;
    };
  }, []);

  const clearTimer = useCallback(() => {
    if (timerRef.current !== null) {
      clearTimeout(timerRef.current);
      timerRef.current = null;
    }
  }, []);

  const stopStream = useCallback(() => {
    streamRef.current?.getTracks().forEach((track) => track.stop());
    streamRef.current = null;
  }, []);

  const abort = useCallback(
    (updateState = true) => {
      generationRef.current += 1;
      clearTimer();
      const recorder = recorderRef.current;
      recorderRef.current = null;
      if (recorder) {
        recorder.ondataavailable = null;
        recorder.onstop = null;
        recorder.onerror = null;
        try {
          if (recorder.state !== "inactive") recorder.stop();
        } catch {
          // Already stopped.
        }
      }
      stopStream();
      chunksRef.current = [];
      activeRef.current = false;
      busyRef.current = false;
      if (updateState) {
        setActive(false);
        setBusy(false);
      }
    },
    [clearTimer, stopStream],
  );

  // A different chat/issue/annotation, a closed composer, or a disabled one
  // must never receive audio started for another target.
  useEffect(() => {
    return () => {
      abort();
      setNotice(null);
    };
  }, [scope, hidden, disabled, abort]);

  useEffect(
    () => () => {
      abort(false);
    },
    [abort],
  );

  const fail = useCallback((kind: WebVoiceNotice) => {
    setNotice(kind);
    activeRef.current = false;
    busyRef.current = false;
    setActive(false);
    setBusy(false);
  }, []);

  const transcribe = useCallback(
    async (blob: Blob, generation: number) => {
      if (generation !== generationRef.current) return;
      if (blob.size === 0) {
        fail("no_speech");
        return;
      }
      try {
        const wav = await blobToWav(blob);
        if (generation !== generationRef.current) return;
        const response = await fetch(
          `/api/local-voice/transcribe?lang=${encodeURIComponent(speechLanguage())}`,
          {
            method: "POST",
            headers: { "Content-Type": "audio/wav" },
            body: wav,
            credentials: "same-origin",
          },
        );
        if (generation !== generationRef.current) return;
        if (response.status === 503 || response.status === 404) {
          resetHealthCache();
          setAvailable(false);
          fail("unavailable");
          return;
        }
        if (!response.ok) {
          fail("transcription_failed");
          return;
        }
        const payload = (await response.json()) as { text?: string };
        const text = (payload.text ?? "").trim();
        if (!text) {
          fail("no_speech");
          return;
        }
        callbacks.current.insert(text);
        activeRef.current = false;
        busyRef.current = false;
        setActive(false);
        setBusy(false);
      } catch {
        if (generation === generationRef.current) fail("transcription_failed");
      }
    },
    [fail],
  );

  const stopRecording = useCallback(() => {
    clearTimer();
    const recorder = recorderRef.current;
    if (!recorder) return;
    busyRef.current = true;
    setBusy(true);
    try {
      if (recorder.state !== "inactive") recorder.stop();
    } catch {
      fail("microphone_failed");
    }
  }, [clearTimer, fail]);

  const startRecording = useCallback(async () => {
    if (hiddenRef.current || disabledRef.current || activeRef.current || busyRef.current) return;
    setNotice(null);
    busyRef.current = true;
    setBusy(true);
    const generation = generationRef.current;
    try {
      const stream = await navigator.mediaDevices.getUserMedia({ audio: true });
      if (generation !== generationRef.current || hiddenRef.current || disabledRef.current) {
        stream.getTracks().forEach((track) => track.stop());
        busyRef.current = false;
        setBusy(false);
        return;
      }
      const preferred = ["audio/webm;codecs=opus", "audio/webm", "audio/ogg;codecs=opus"];
      const mimeType = preferred.find((type) => MediaRecorder.isTypeSupported(type));
      const recorder = mimeType ? new MediaRecorder(stream, { mimeType }) : new MediaRecorder(stream);
      streamRef.current = stream;
      chunksRef.current = [];
      recorderRef.current = recorder;
      recorder.ondataavailable = (event) => {
        if (event.data.size > 0) chunksRef.current.push(event.data);
      };
      recorder.onerror = () => {
        stopStream();
        chunksRef.current = [];
        recorderRef.current = null;
        fail("microphone_failed");
      };
      recorder.onstop = () => {
        if (generation !== generationRef.current) return;
        const chunks = chunksRef.current;
        chunksRef.current = [];
        recorderRef.current = null;
        stopStream();
        activeRef.current = false;
        setActive(false);
        const blob = new Blob(chunks, { type: recorder.mimeType || mimeType || "audio/webm" });
        void transcribe(blob, generation);
      };
      recorder.start();
      activeRef.current = true;
      busyRef.current = false;
      setActive(true);
      setBusy(false);
      timerRef.current = setTimeout(() => {
        if (recorderRef.current && activeRef.current) stopRecording();
      }, MAX_RECORDING_MS);
    } catch (error) {
      const name = error instanceof DOMException ? error.name : "";
      if (name === "NotAllowedError" || name === "SecurityError") {
        fail("permission_denied");
      } else if (name === "NotFoundError" || name === "DevicesNotFoundError") {
        fail("no_microphone");
      } else {
        fail("microphone_failed");
      }
    }
  }, [fail, stopRecording, stopStream, transcribe]);

  const toggle = useCallback(() => {
    if (activeRef.current) {
      stopRecording();
      return;
    }
    void startRecording();
  }, [startRecording, stopRecording]);

  return {
    available,
    active,
    busy,
    notice,
    disabled: disabled || hidden,
    toggle,
  };
}