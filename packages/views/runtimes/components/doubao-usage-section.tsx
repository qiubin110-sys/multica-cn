"use client";

import { useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { BarChart3 } from "@multica/ui/icons";
import { Skeleton } from "@multica/ui/components/ui/skeleton";
import { cn } from "@multica/ui/lib/utils";
import type { AgentRuntime, RuntimeRateLimitUsageDay } from "@multica/core/types";
import { runtimeRateLimitsOptions } from "@multica/core/runtimes/queries";
import { KpiCard } from "./shared";
import { useT, useTimeAgo } from "../../i18n";
import { ObjectSectionCard, ObjectSectionEmpty } from "../../layout/object-page";
import { Segmented } from "../../dashboard/components/dashboard-shared";

const PERIOD_OPTIONS = [
  { label: "7d", value: 7 },
  { label: "30d", value: 30 },
] as const;

type DoubaoPeriod = (typeof PERIOD_OPTIONS)[number]["value"];

/**
 * Doubao's CLI does not report per-task tokens, but its official quota-detail
 * page exposes a trailing 30-day points-consumption statistics endpoint. The
 * daemon carries that summary on the rate-limit snapshot (every 10 minutes),
 * and this panel renders it with the same KPI + daily chart language as the
 * generic usage section.
 */
export function DoubaoUsageSection({ runtime }: { runtime: AgentRuntime }) {
  const { t, i18n } = useT("runtimes");
  const timeAgo = useTimeAgo();
  const { data, isLoading } = useQuery(runtimeRateLimitsOptions(runtime.id));
  const [period, setPeriod] = useState<DoubaoPeriod>(30);

  const rateLimits = data?.rate_limits ?? null;
  const usage = rateLimits?.usage;
  const locales = i18n.resolvedLanguage ?? i18n.language;
  const rows = useMemo(() => usage?.daily.slice(-period) ?? [], [usage, period]);

  const formatPoints = (value: number) =>
    new Intl.NumberFormat(locales, { maximumFractionDigits: 2 }).format(value);

  if (isLoading) {
    return (
      <div className="space-y-4">
        <Skeleton className="h-28 w-full rounded-lg" />
        <Skeleton className="h-60 w-full rounded-lg" />
      </div>
    );
  }

  if (!usage || usage.daily.length === 0) {
    return (
      <ObjectSectionEmpty
        icon={BarChart3}
        title={t(($) => $.usage.doubao_usage_empty_title)}
        description={t(($) => $.usage.doubao_usage_empty_hint)}
      />
    );
  }

  const actualDays = rows.length;
  const total = rows.reduce((sum, day) => sum + day.total, 0);
  const deducted = rows.reduce((sum, day) => sum + day.deducted, 0);
  const exempted = rows.reduce((sum, day) => sum + day.exempted, 0);
  const dailyAverage = actualDays > 0 ? total / actualDays : 0;

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-end gap-3">
        <span className="text-caption uppercase tracking-wider text-muted-foreground">
          {t(($) => $.usage.period_label)}
        </span>
        <Segmented
          label={t(($) => $.usage.period_label)}
          value={period}
          onChange={setPeriod}
          options={PERIOD_OPTIONS}
        />
      </div>

      <div className="grid grid-cols-1 divide-y rounded-lg border bg-card sm:grid-cols-3 sm:divide-x sm:divide-y-0">
        <KpiCard
          label={t(($) => $.usage.doubao_kpi_total_label, { days: actualDays })}
          value={formatPoints(total)}
          accent="brand"
          hint={t(($) => $.usage.doubao_kpi_total_hint, {
            avg: formatPoints(dailyAverage),
          })}
        />
        <KpiCard
          label={t(($) => $.usage.doubao_kpi_deducted_label)}
          value={formatPoints(deducted)}
          hint={t(($) => $.usage.doubao_kpi_deducted_hint)}
        />
        <KpiCard
          label={t(($) => $.usage.doubao_kpi_exempted_label)}
          value={formatPoints(exempted)}
          hint={t(($) => $.usage.doubao_kpi_exempted_hint)}
        />
      </div>

      <ObjectSectionCard>
        <div className="flex min-w-0 items-center gap-3 px-4 py-3 text-caption text-muted-foreground">
          <span className="min-w-0 truncate">
            {t(($) => $.usage.doubao_official_caption)}
          </span>
          {rateLimits?.observed_at && (
            <span className="ml-auto shrink-0 tabular-nums">
              {t(($) => $.rate_limits.updated, {
                ago: timeAgo(rateLimits.observed_at),
              })}
            </span>
          )}
        </div>
        <div className="border-t px-4 py-4">
          <div className="mb-3 flex flex-wrap items-center gap-x-4 gap-y-2">
            <h4 className="text-label font-medium">
              {t(($) => $.usage.doubao_daily_title)}
            </h4>
            <span className="text-caption text-muted-foreground tabular-nums">
              {t(($) => $.usage.doubao_daily_peak, {
                value: formatPoints(Math.max(...rows.map((day) => day.total), 0)),
              })}
            </span>
            <span className="ml-auto flex items-center gap-3 text-caption text-muted-foreground">
              <span className="flex items-center gap-1.5">
                <span aria-hidden="true" className="size-2 rounded-sm bg-brand" />
                {t(($) => $.usage.doubao_legend_deducted)}
              </span>
              <span className="flex items-center gap-1.5">
                <span aria-hidden="true" className="size-2 rounded-sm bg-brand/30" />
                {t(($) => $.usage.doubao_legend_exempted)}
              </span>
            </span>
          </div>

          {total <= 0 ? (
            <p className="py-10 text-center text-caption text-muted-foreground">
              {t(($) => $.usage.doubao_chart_empty)}
            </p>
          ) : (
            <DailyPointsBars rows={rows} formatPoints={formatPoints} />
          )}
        </div>
      </ObjectSectionCard>
    </div>
  );
}

function DailyPointsBars({
  rows,
  formatPoints,
}: {
  rows: RuntimeRateLimitUsageDay[];
  formatPoints: (value: number) => string;
}) {
  const { t } = useT("runtimes");
  const peak = Math.max(...rows.map((day) => day.total), 1);
  const firstDate = rows[0]?.date ?? "";
  const lastDate = rows[rows.length - 1]?.date ?? "";
  const midDate = rows[Math.floor((rows.length - 1) / 2)]?.date ?? "";

  return (
    <div>
      <div className="flex h-44 items-end gap-1">
        {rows.map((day) => {
          const totalPct = (day.total / peak) * 100;
          const deductedPct =
            day.total > 0 ? (day.deducted / day.total) * 100 : 0;
          const exemptedPct =
            day.total > 0 ? (day.exempted / day.total) * 100 : 0;
          const title = t(($) => $.usage.doubao_daily_tooltip, {
            date: day.date,
            total: formatPoints(day.total),
            deducted: formatPoints(day.deducted),
            exempted: formatPoints(day.exempted),
          });
          return (
            <div
              key={day.date}
              title={title}
              aria-label={title}
              className="group flex h-full min-w-0 flex-1 items-end justify-center"
            >
              {day.total <= 0 ? (
                <span className="h-0.5 w-full max-w-3 rounded-full bg-muted-foreground/15" />
              ) : (
                <span
                  className="flex w-full max-w-3 flex-col justify-end overflow-hidden rounded-t-sm transition-opacity group-hover:opacity-80"
                  style={{ height: `${Math.max(totalPct, 2)}%` }}
                >
                  {exemptedPct > 0 && (
                    <span
                      className="w-full bg-brand/30"
                      style={{ height: `${exemptedPct}%` }}
                    />
                  )}
                  {deductedPct > 0 && (
                    <span
                      className="w-full bg-brand"
                      style={{ height: `${deductedPct}%` }}
                    />
                  )}
                </span>
              )}
            </div>
          );
        })}
      </div>
      <div
        className={cn(
          "mt-2 flex justify-between text-caption tabular-nums text-muted-foreground",
          rows.length <= 2 && "hidden",
        )}
      >
        <span>{firstDate.slice(5)}</span>
        {rows.length > 2 && <span>{midDate.slice(5)}</span>}
        <span>{lastDate.slice(5)}</span>
      </div>
    </div>
  );
}