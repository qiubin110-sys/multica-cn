"use client";

import { useEffect, useState } from "react";
import { captureException } from "@multica/core/analytics";
import type { SupportedLocale } from "@multica/core/i18n";
import { resolveEmergencyLocale } from "./emergency-locale";
import { HTML_LANG } from "@/lib/html-lang";

/**
 * Route-level error boundary for the web app. Next.js renders this (replacing
 * the root layout) when an error escapes everything below it — the full-page
 * white-screen case. React catches these before they reach window.onerror, so
 * posthog-js's automatic exception capture never sees them; we report them
 * explicitly here. Section-level failures are handled in place by
 * `@multica/ui` ErrorBoundary and don't reach this far.
 */

// After a web redeploy, a tab that is still running the previous build can ask
// for a route chunk whose hashed filename no longer exists. Next surfaces that
// as a ChunkLoadError in this boundary. A single hard reload fetches the new
// document with the current chunk map, so recover automatically once and keep
// a cooldown guard to avoid a reload loop if the chunk is genuinely missing.
const CHUNK_RELOAD_KEY = "multica:chunk-reload-at";
const CHUNK_RELOAD_COOLDOWN_MS = 15_000;
const CHUNK_ERROR_PATTERN =
  /ChunkLoadError|Failed to load chunk|Loading chunk [\w-]+ failed|Loading CSS chunk|Failed to fetch dynamically imported module|error loading dynamically imported module|Importing a module script failed/i;
const CHUNK_URL_PATTERN = /https?:\/\/[^\s)"']+\.(?:js|css)(?:\?[^\s)"']*)?/gi;

export function isChunkLoadError(error: unknown): boolean {
  if (error && typeof error === "object") {
    const { name, message } = error as { name?: unknown; message?: unknown };
    return (
      (typeof name === "string" && CHUNK_ERROR_PATTERN.test(name)) ||
      (typeof message === "string" && CHUNK_ERROR_PATTERN.test(message))
    );
  }
  return typeof error === "string" && CHUNK_ERROR_PATTERN.test(error);
}

const reportedErrors = new WeakSet<object>();

function reportClientError(error: Error & { digest?: string }) {
  if (typeof window === "undefined") return;
  if (typeof error === "object" && error !== null) {
    if (reportedErrors.has(error)) return;
    reportedErrors.add(error);
  }
  try {
    const scripts = Array.from(document.scripts)
      .map((s) => s.src)
      .filter(Boolean)
      .slice(-40);
    const payload = {
      name: error?.name,
      message: String(error?.message ?? "").slice(0, 4000),
      stack: String(error?.stack ?? "").slice(0, 8000),
      digest: error?.digest,
      chunk: isChunkLoadError(error),
      href: window.location.href,
      referrer: document.referrer,
      ua: navigator.userAgent,
      language: navigator.language,
      scripts,
    };
    const body = JSON.stringify(payload);
    void fetch("/client-error-report", {
      method: "POST",
      headers: { "content-type": "application/json" },
      body,
      keepalive: true,
      credentials: "omit",
    }).catch(() => {});
  } catch {
    // Diagnostics must never break the error page itself.
  }
}

function extractChunkUrls(error: unknown): string[] {
  const text = [
    error && typeof error === "object"
      ? `${(error as { message?: unknown }).message ?? ""}\n${(error as { stack?: unknown }).stack ?? ""}`
      : String(error ?? ""),
  ].join("\n");
  const urls = new Set<string>();
  for (const match of text.matchAll(CHUNK_URL_PATTERN)) urls.add(match[0]);
  return Array.from(urls);
}

let chunkRecoveryInFlight = false;

// After a service restart or frontend rebuild, a normal reload can reuse a
// stale cached response for an old chunk URL. Re-fetch each failed chunk with
// cache: "reload" so the HTTP cache is refreshed, then reload the document.
async function recoverFromChunkError(error: unknown) {
  if (typeof window === "undefined" || chunkRecoveryInFlight) return;
  chunkRecoveryInFlight = true;
  try {
    const urls = extractChunkUrls(error);
    if (urls.length > 0) {
      await Promise.allSettled(
        urls.map((url) => fetch(url, { cache: "reload", credentials: "omit" })),
      );
    }
  } catch {
    // Best-effort cache refresh; still reload the document below.
  } finally {
    chunkRecoveryInFlight = false;
  }
  window.location.reload();
}

function tryReloadOnce(error?: unknown) {
  try {
    const lastReload = Number(window.sessionStorage.getItem(CHUNK_RELOAD_KEY) ?? "0");
    if (
      Number.isFinite(lastReload) &&
      lastReload > 0 &&
      Date.now() - lastReload < CHUNK_RELOAD_COOLDOWN_MS
    ) {
      return;
    }
    window.sessionStorage.setItem(CHUNK_RELOAD_KEY, String(Date.now()));
  } catch {
    return;
  }
  void recoverFromChunkError(error);
}

export default function GlobalError({
  error,
  reset,
}: {
  error: Error & { digest?: string };
  reset: () => void;
}) {
  const [locale, setLocale] = useState<SupportedLocale | null>(null);
  const copy = EMERGENCY_COPY[locale ?? "en"];

  useEffect(() => {
    captureException(error, { source: "global-error", digest: error.digest });
    reportClientError(error);
    setLocale(resolveEmergencyLocale());
    if (isChunkLoadError(error)) tryReloadOnce(error);
  }, [error]);

  return (
    <html
      lang={locale ? HTML_LANG[locale] : undefined}
      suppressHydrationWarning
    >
      <body
        style={{
          display: "flex",
          minHeight: "100vh",
          alignItems: "center",
          justifyContent: "center",
          fontFamily: "system-ui, sans-serif",
        }}
      >
        <div style={{ maxWidth: 420, textAlign: "center" }}>
          <h1 style={{ fontSize: 18, fontWeight: 600 }}>{copy.title}</h1>
          <p style={{ marginTop: 8, color: "#666" }}>{copy.description}</p>
          <button
            type="button"
            onClick={() => {
              if (isChunkLoadError(error)) {
                void recoverFromChunkError(error);
                return;
              }
              reset();
            }}
            // This boundary replaces the root layout, so neither design
            // tokens nor utility classes are available here. Keep this 6px
            // fallback aligned with the resolved product `radius-md`.
            style={{
              marginTop: 16,
              padding: "8px 16px",
              borderRadius: 6,
              border: "1px solid #ccc",
              cursor: "pointer",
            }}
          >
            {copy.reload}
          </button>
        </div>
      </body>
    </html>
  );
}

// GlobalError replaces the root layout, so it cannot use the normal i18n
// provider. Keep this provider-less copy aligned with the corresponding error
// language in packages/views/locales whenever those translations are revised.
const EMERGENCY_COPY = {
  en: {
    title: "Something went wrong",
    description: "The page hit an unexpected error. Try reloading.",
    reload: "Reload",
  },
  "zh-Hans": {
    title: "出现了问题",
    description: "页面发生意外错误，请尝试重新加载。",
    reload: "重新加载",
  },
  "zh-Hant": {
    title: "發生了問題",
    description: "頁面發生意外錯誤，請嘗試重新載入。",
    reload: "重新載入",
  },
  ja: {
    title: "問題が発生しました",
    description:
      "ページで予期しないエラーが発生しました。再読み込みしてください。",
    reload: "再読み込み",
  },
  ko: {
    title: "문제가 발생했습니다",
    description: "페이지에서 예기치 않은 오류가 발생했습니다. 다시 불러오세요.",
    reload: "다시 불러오기",
  },
  fr: {
    title: "Une erreur s'est produite",
    description:
      "La page a rencontré une erreur inattendue. Essayez de la recharger.",
    reload: "Recharger",
  },
  es: {
    title: "Algo ha ido mal",
    description:
      "La página ha tenido un error inesperado. Prueba a recargarla.",
    reload: "Recargar",
  },
  ru: {
    title: "Что-то пошло не так",
    description: "На странице произошла непредвиденная ошибка. Попробуйте перезагрузить.",
    reload: "Перезагрузить",
  },
  "pt-BR": {
    title: "Algo deu errado",
    description:
      "A página encontrou um erro inesperado. Tente recarregar.",
    reload: "Recarregar",
  },
} as const;
