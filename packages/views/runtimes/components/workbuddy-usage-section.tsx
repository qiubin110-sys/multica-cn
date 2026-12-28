"use client";

import { useQuery } from "@tanstack/react-query";
import { Coins } from "@multica/ui/icons";
import { Skeleton } from "@multica/ui/components/ui/skeleton";
import type { AgentRuntime } from "@multica/core/types";
import { runtimeRateLimitsOptions } from "@multica/core/runtimes/queries";
import { KpiCard } from "./shared";
import { useLocale, useT, useTimeAgo } from "../../i18n";
import { ObjectSectionEmpty } from "../../layout/object-page";

/**
 * WorkBuddy's official billing endpoint returns the account-wide points
 * balance. It is not this runtime's task spend and the official API exposes no
 * daily deduction ledger, so this block shows only the account-level balance;
 * per-task activity lives above in RuntimeTaskUsageSection. The per-package
 * breakdown is intentionally omitted because it is dominated by gift/promo
 * rows and adds noise without changing the account total.
 */
export function WorkBuddyUsageSection({ runtime }: { runtime: AgentRuntime }) {
  const { t } = useT("runtimes");
  const locale = useLocale();
  const timeAgo = useTimeAgo();
  const { data, isLoading } = useQuery(runtimeRateLimitsOptions(runtime.id));

  const rateLimits = data?.rate_limits ?? null;
  const credits = rateLimits?.account_credits;

  const formatAmount = (value: number) =>
    new Intl.NumberFormat(locale, { maximumFractionDigits: 2 }).format(value);

  if (isLoading) {
    return (
      <div className="space-y-4">
        <Skeleton className="h-28 w-full rounded-lg" />
        <Skeleton className="h-6 w-2/3" />
      </div>
    );
  }

  if (!credits) {
    return (
      <ObjectSectionEmpty
        icon={Coins}
        title={t(($) => $.usage.workbuddy_usage_empty_title)}
        description={t(($) => $.usage.workbuddy_usage_empty_hint)}
      />
    );
  }

  const totalSize = credits.total_size > 0 ? credits.total_size : credits.total;

  return (
    <div className="space-y-3">
      <div className="grid grid-cols-1 divide-y rounded-lg border bg-card sm:grid-cols-3 sm:divide-x sm:divide-y-0">
        <KpiCard
          label={t(($) => $.usage.workbuddy_kpi_remaining)}
          value={formatAmount(credits.total)}
          accent="brand"
        />
        <KpiCard
          label={t(($) => $.usage.workbuddy_kpi_total)}
          value={formatAmount(totalSize)}
        />
        <KpiCard
          label={t(($) => $.usage.workbuddy_kpi_used)}
          value={formatAmount(Math.max(0, credits.used))}
        />
      </div>

      <div className="flex min-w-0 flex-wrap items-center gap-3 px-1 text-caption text-muted-foreground">
        <span className="min-w-0 flex-1">
          {t(($) => $.usage.workbuddy_official_caption)}
        </span>
        {rateLimits?.observed_at && (
          <span className="shrink-0 tabular-nums">
            {t(($) => $.rate_limits.updated, {
              ago: timeAgo(rateLimits.observed_at),
            })}
          </span>
        )}
      </div>
    </div>
  );
}