"use client";

import type { RuntimeRateLimitBYOK } from "@multica/core/types";
import { cn } from "@multica/ui/lib/utils";
import { useT } from "../../i18n";

export function formatBYOKTokens(n: number | undefined): string {
  if (!n || n <= 0) return "0";
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1).replace(/\.0$/, "")}M`;
  if (n >= 1_000) return `${(n / 1_000).toFixed(1).replace(/\.0$/, "")}K`;
  return String(n);
}

export function BYOKStatusBadge({ status }: { status: RuntimeRateLimitBYOK["status"] }) {
  const { t } = useT("runtimes");
  const label =
    status === "available"
      ? t(($) => $.rate_limits.byok_status_available)
      : status === "auth_invalid"
        ? t(($) => $.rate_limits.byok_status_auth_invalid)
        : status === "quota_exhausted"
          ? t(($) => $.rate_limits.byok_status_quota_exhausted)
          : t(($) => $.rate_limits.byok_status_unreachable);
  const tone =
    status === "available"
      ? "text-foreground"
      : status === "unreachable"
        ? "text-warning"
        : "text-destructive";
  return (
    <span className={cn("inline-flex items-center gap-1.5 font-medium", tone)}>
      <span aria-hidden="true" className="size-1.5 rounded-full bg-current" />
      {label}
    </span>
  );
}

/**
 * Quota-card body for an openai_compatible BYOK runtime. Shows the four-way
 * probe verdict plus this runtime's local token consumption. The upstream
 * platform has no account-balance API, so no wallet numbers are fabricated.
 */
export function BYOKQuotaDetails({
  byok,
  variant,
}: {
  byok: RuntimeRateLimitBYOK;
  variant: "popover" | "detail";
}) {
  const { t } = useT("runtimes");
  const models = byok.model_count ?? 0;
  const defaultModel = byok.default_model?.trim() ?? "";
  const capability =
    byok.capability_level === "L0"
      ? t(($) => $.rate_limits.byok_capability_l0)
      : t(($) => $.rate_limits.byok_capability_l1);
  const today = formatBYOKTokens(byok.usage_today_tokens);
  const month = formatBYOKTokens(byok.usage_30d_tokens);
  const hasUsage = (byok.usage_today_tokens ?? 0) > 0 || (byok.usage_30d_tokens ?? 0) > 0;

  if (variant === "popover") {
    return (
      <div className="space-y-1.5 text-caption">
        <div className="flex items-center justify-between gap-3">
          <span className="text-muted-foreground">{t(($) => $.rate_limits.byok_status)}</span>
          <BYOKStatusBadge status={byok.status} />
        </div>
        <div className="flex items-center justify-between gap-3">
          <span className="shrink-0 text-muted-foreground">{t(($) => $.rate_limits.byok_models)}</span>
          <span className="min-w-0 truncate text-right tabular-nums text-foreground">
            {t(($) => $.rate_limits.byok_models_count, { count: models })}
            {defaultModel && (
              <span className="ml-1 text-micro text-muted-foreground">{defaultModel}</span>
            )}
          </span>
        </div>
        <div className="flex items-center justify-between gap-3">
          <span className="text-muted-foreground">{t(($) => $.rate_limits.byok_capability)}</span>
          <span className="text-foreground">{capability}</span>
        </div>
        <div className="flex items-center justify-between gap-3">
          <span className="shrink-0 text-muted-foreground">{t(($) => $.rate_limits.byok_local_usage)}</span>
          <span className="min-w-0 truncate text-right tabular-nums text-foreground">
            {hasUsage
              ? t(($) => $.rate_limits.byok_usage_compact, { today, month })
              : t(($) => $.rate_limits.byok_no_usage)}
          </span>
        </div>
        <p className="pt-0.5 text-micro leading-relaxed text-muted-foreground">
          {t(($) => $.rate_limits.byok_note)}
        </p>
      </div>
    );
  }

  return (
    <div className="divide-y divide-border/50">
      <div className="grid grid-cols-[minmax(0,9.5rem)_minmax(0,1fr)] items-center gap-x-5 px-4 py-3">
        <span className="text-label font-medium">{t(($) => $.rate_limits.byok_status)}</span>
        <div className="min-w-0">
          <BYOKStatusBadge status={byok.status} />
        </div>
      </div>
      <div className="grid grid-cols-[minmax(0,9.5rem)_minmax(0,1fr)] items-center gap-x-5 px-4 py-3">
        <span className="text-label font-medium">{t(($) => $.rate_limits.byok_models)}</span>
        <div className="min-w-0">
          <p className="truncate text-body font-medium tabular-nums">
            {t(($) => $.rate_limits.byok_models_count, { count: models })}
          </p>
          {defaultModel && (
            <p className="truncate text-caption text-muted-foreground">
              {t(($) => $.rate_limits.byok_default_model)} · {defaultModel}
            </p>
          )}
        </div>
      </div>
      <div className="grid grid-cols-[minmax(0,9.5rem)_minmax(0,1fr)] items-center gap-x-5 px-4 py-3">
        <span className="text-label font-medium">{t(($) => $.rate_limits.byok_capability)}</span>
        <div className="min-w-0">
          <p className="text-body font-medium">{capability}</p>
        </div>
      </div>
      <div className="grid grid-cols-[minmax(0,9.5rem)_minmax(0,1fr)] items-center gap-x-5 px-4 py-3">
        <span className="text-label font-medium">{t(($) => $.rate_limits.byok_local_usage)}</span>
        <div className="min-w-0 space-y-0.5">
          <p className="text-body font-medium tabular-nums">
            {t(($) => $.rate_limits.byok_usage_detail, { today, month })}
          </p>
          <p className="text-caption text-muted-foreground">{t(($) => $.rate_limits.byok_note)}</p>
        </div>
      </div>
    </div>
  );
}
