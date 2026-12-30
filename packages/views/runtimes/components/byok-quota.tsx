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
 * Compact quota-rail meter for an openai_compatible custom runtime: model ID
 * on the left, today's token usage on the right, and the same thin bar as the
 * CLI quota rows. When the upstream exposes no total quota the bar fills to
 * 100%; when `usage_today_limit_tokens` is known it shows real used/limit.
 */
export function BYOKQuotaMeter({
  byok,
  muted,
}: {
  byok: RuntimeRateLimitBYOK;
  muted?: boolean;
}) {
  const { t } = useT("runtimes");
  const model = byok.active_model?.trim() || byok.default_model?.trim() || "—";
  const used = byok.usage_today_tokens ?? 0;
  const limit = byok.usage_today_limit_tokens ?? 0;
  const hasLimit = limit > 0;
  const usedPercent = hasLimit ? Math.min(100, Math.max(0, (used / limit) * 100)) : 100;
  const over = hasLimit && used > limit;
  const near = hasLimit && usedPercent >= 85;
  const fill = muted
    ? "bg-muted-foreground/35"
    : over
      ? "bg-destructive"
      : near
        ? "bg-warning"
        : "bg-foreground/55";
  const usageLabel = t(($) => $.rate_limits.byok_today_usage, {
    tokens: formatBYOKTokens(used),
  });

  return (
    <div className="space-y-1">
      <div className="flex items-baseline justify-between gap-3 text-caption">
        <span
          className={cn(
            "truncate",
            muted ? "text-muted-foreground" : "text-foreground",
          )}
        >
          {model}
        </span>
        <span
          className={cn(
            "shrink-0 font-medium tabular-nums",
            muted
              ? "text-muted-foreground"
              : over
                ? "text-destructive"
                : near
                  ? "text-warning"
                  : "text-muted-foreground",
          )}
        >
          {usageLabel}
        </span>
      </div>
      <div
        role="meter"
        aria-label={model}
        aria-valuemin={0}
        aria-valuemax={100}
        aria-valuenow={Math.round(usedPercent)}
        className="relative h-1 w-full rounded-full bg-foreground/10"
      >
        <div
          className={cn(
            "absolute inset-y-0 left-0 rounded-full transition-[width,background-color] duration-200 ease-ui-out motion-reduce:transition-none",
            fill,
          )}
          style={{ width: `${usedPercent}%` }}
        />
      </div>
    </div>
  );
}

/**
 * Detailed BYOK section for the runtime detail page (not the quota rail).
 * Shows the four-way probe verdict, model catalog summary, capability level
 * and local token consumption.
 */
export function BYOKQuotaDetails({ byok }: { byok: RuntimeRateLimitBYOK }) {
  const { t } = useT("runtimes");
  const models = byok.model_count ?? 0;
  const defaultModel = byok.default_model?.trim() ?? "";
  const activeModel = byok.active_model?.trim() ?? "";
  const capability =
    byok.capability_level === "L0"
      ? t(($) => $.rate_limits.byok_capability_l0)
      : t(($) => $.rate_limits.byok_capability_l1);
  const limit = byok.usage_today_limit_tokens ?? 0;
  const today =
    limit > 0
      ? `${formatBYOKTokens(byok.usage_today_tokens)} / ${formatBYOKTokens(limit)}`
      : formatBYOKTokens(byok.usage_today_tokens);
  const month = formatBYOKTokens(byok.usage_30d_tokens);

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
          {activeModel ? (
            <p className="truncate text-caption text-muted-foreground">
              {t(($) => $.rate_limits.byok_active_model)} · {activeModel}
            </p>
          ) : (
            defaultModel && (
              <p className="truncate text-caption text-muted-foreground">
                {t(($) => $.rate_limits.byok_default_model)} · {defaultModel}
              </p>
            )
          )}
          {activeModel && defaultModel && activeModel !== defaultModel && (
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
