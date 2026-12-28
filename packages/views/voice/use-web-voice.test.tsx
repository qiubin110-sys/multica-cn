import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { resetWebVoiceProbeCache, useWebVoice } from "./use-web-voice";

class FakeMediaRecorder {
  static isTypeSupported = vi.fn(() => true);
  state: "inactive" | "recording" = "inactive";
  mimeType = "audio/webm;codecs=opus";
  ondataavailable: ((event: { data: Blob }) => void) | null = null;
  onstop: (() => void) | null = null;
  onerror: (() => void) | null = null;

  start() {
    this.state = "recording";
  }

  stop() {
    this.state = "inactive";
    this.ondataavailable?.({ data: new Blob(["recorded audio"]) });
    this.onstop?.();
  }
}

class FakeAudioContext {
  async decodeAudioData() {
    return { duration: 0.25 };
  }
  async close() {}
}

class FakeOfflineAudioContext {
  createBufferSource() {
    return { buffer: null, connect: () => undefined, start: () => undefined };
  }
  async startRendering() {
    return { getChannelData: () => new Float32Array(1600) };
  }
}

const originalMediaDevices = navigator.mediaDevices;

function installBrowserMocks() {
  Object.defineProperty(navigator, "mediaDevices", {
    configurable: true,
    value: { getUserMedia: vi.fn(async () => ({ getTracks: () => [{ stop: vi.fn() }] })) },
  });
  vi.stubGlobal("MediaRecorder", FakeMediaRecorder);
  vi.stubGlobal("AudioContext", FakeAudioContext);
  vi.stubGlobal("OfflineAudioContext", FakeOfflineAudioContext);
}

function jsonResponse(status: number, body: unknown): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: async () => body,
  } as Response;
}

function installFetch(transcript = "测试语音") {
  const fetchMock = vi.fn(async (input: RequestInfo | URL, _init?: RequestInit) => {
    const url = String(input);
    if (url.includes("/api/local-voice/health")) return jsonResponse(200, { available: true });
    if (url.includes("/api/local-voice/transcribe")) return jsonResponse(200, { text: transcript });
    throw new Error(`unexpected fetch: ${url}`);
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

beforeEach(() => {
  resetWebVoiceProbeCache();
  installBrowserMocks();
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  Object.defineProperty(navigator, "mediaDevices", {
    configurable: true,
    value: originalMediaDevices,
  });
});

describe("useWebVoice", () => {
  it("becomes available after the local health check and inserts the transcript", async () => {
    const fetchMock = installFetch("测试语音");
    const insert = vi.fn(() => true);
    const hook = renderHook(() => useWebVoice({ insert, scope: "chat-1" }));

    await waitFor(() => expect(hook.result.current.available).toBe(true));

    act(() => hook.result.current.toggle());
    await waitFor(() => expect(hook.result.current.active).toBe(true));

    act(() => hook.result.current.toggle());
    await waitFor(() => expect(insert).toHaveBeenCalledWith("测试语音"));
    expect(hook.result.current.active).toBe(false);
    expect(hook.result.current.busy).toBe(false);
    expect(hook.result.current.notice).toBeNull();

    const transcribeCall = fetchMock.mock.calls.find(([url]) =>
      String(url).includes("/api/local-voice/transcribe"),
    );
    expect(transcribeCall).toBeDefined();
    const init = transcribeCall?.[1] as RequestInit | undefined;
    const body = init?.body as Blob;
    expect(body.type).toBe("audio/wav");
    const header = new TextDecoder().decode((await body.arrayBuffer()).slice(0, 4));
    expect(header).toBe("RIFF");
  });

  it("reports denied microphone permission and returns to idle", async () => {
    installFetch();
    Object.defineProperty(navigator, "mediaDevices", {
      configurable: true,
      value: {
        getUserMedia: vi.fn(async () => {
          throw new DOMException("denied", "NotAllowedError");
        }),
      },
    });
    const hook = renderHook(() => useWebVoice({ insert: vi.fn(() => true), scope: "chat-1" }));
    await waitFor(() => expect(hook.result.current.available).toBe(true));

    act(() => hook.result.current.toggle());
    await waitFor(() => expect(hook.result.current.notice).toBe("permission_denied"));
    expect(hook.result.current.active).toBe(false);
    expect(hook.result.current.busy).toBe(false);
  });

  it("drops a recording when the composer switches scope", async () => {
    const fetchMock = installFetch("should not land");
    const insert = vi.fn(() => true);
    const hook = renderHook(
      ({ scope }: { scope: string }) => useWebVoice({ insert, scope }),
      { initialProps: { scope: "chat-1" } },
    );
    await waitFor(() => expect(hook.result.current.available).toBe(true));
    act(() => hook.result.current.toggle());
    await waitFor(() => expect(hook.result.current.active).toBe(true));

    hook.rerender({ scope: "chat-2" });
    await waitFor(() => expect(hook.result.current.active).toBe(false));
    expect(
      fetchMock.mock.calls.some(([url]) => String(url).includes("/transcribe")),
    ).toBe(false);
    expect(insert).not.toHaveBeenCalled();
  });

  it("reports no_speech when the service returns an empty transcript", async () => {
    installFetch("");
    const insert = vi.fn(() => true);
    const hook = renderHook(() => useWebVoice({ insert, scope: "chat-1" }));
    await waitFor(() => expect(hook.result.current.available).toBe(true));

    act(() => hook.result.current.toggle());
    await waitFor(() => expect(hook.result.current.active).toBe(true));
    act(() => hook.result.current.toggle());
    await waitFor(() => expect(hook.result.current.notice).toBe("no_speech"));
    expect(insert).not.toHaveBeenCalled();
  });
});