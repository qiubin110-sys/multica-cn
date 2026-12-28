"use client";

import { useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import {
  Bar,
  BarChart,
  CartesianGrid,
  Cell,
  XAxis,
  YAxis,
} from "recharts";
import { ChevronRight } from "@multica/ui/icons";
import { Skeleton } from "@multica/ui/components/ui/skeleton";
import {
  Collapsible,
  CollapsibleContent,
  CollapsibleTrigger,
} from "@multica/ui/components/ui/collapsible";
import {
  ChartContainer,
  ChartTooltip,
  ChartTooltipContent,
  type ChartConfig,
} from "@multica/ui/components/ui/chart";
import { CompactNumberFlow } from "@multica/ui/components/ui/number-flow";
import { cn } from "@multica/ui/lib/utils";
import { useWorkspaceId } from "@multica/core/hooks";
import { agentListOptions } from "@multica/core/workspace/queries";
import type {
  AgentRuntime,
  RuntimeTaskUsageDaily,
} from "@multica/core/types";
import { runtimeTaskUsageOptions } from "@multica/core/runtimes/queries";
import { useViewingTimezone } from "../../common/use-viewing-timezone";
import {
  addDaysIso,
  formatShortDate,
  pctChange,
  todayIso,
  weekStartIso,
} from "../utils";
import { KpiCard } from "./shared";
import { ActorAvatar } from "../../common/actor-avatar";
import { ActivityHeatmap } from "./charts";
import { useT } from "../../i18n";
import {
  Segmented,
  TIME_RANGES,
  dimsForDays,
  type Dim,
  type TimeRange as DashboardTimeRange,
} from "../../dashboard/components/dashboard-shared";
import { DimSegmented } from "../../dashboard/components/dim-segmented";

// Mirrors the generic UsageSection period selector: 180-day cache, same
// 7d/30d/90d/180d ranges. The heatmap always shows the trailing 26 weeks.
const PERIODS = TIME_RANGES.filter(
  (r): r is Exclude<(typeof TIME_RANGES)[number], { days: 1 | 365 }> =>
    r.days !== 1 && r.days !== 365,
);
type TimeRange = Exclude<DashboardTimeRange, 1 | 365>;

// Doubao's CLI does not report per-task tokens or fees, so the generic token
// panel is empty for it. Rather than re-label account-wide official points as
// this runtime's spend, this panel renders the SAME template scoped to tasks
// this runtime actually executed: daily/weekly bars, heatmap, by-agent/model
// breakdown and the daily table. Account-wide points stay in their own
// clearly-labelled section below.
export function RuntimeTaskUsageSection({ runtime }: { runtime: AgentRuntime }) {
  const { t, i18n } = useT("runtimes");
  const tz = useViewingTimezone();
  const wsId = useWorkspaceId();
  const { data: rows = [], isLoading } = useQuery(
    runtimeTaskUsageOptions(runtime.id, 180, tz),
  );
  const { data: agents = [] } = useQuery(agentListOptions(wsId));
  const [days, setDays] = useState<TimeRange>(30);

  if (isLoading) {
    return (
      <div className="space-y-5">
        <Skeleton className="h-28 rounded-lg" />
        <Skeleton className="h-56 rounded-lg" />
        <Skeleton className="h-32" />
      </div>
    );
  }

  // Keep the full activity template visible even before this runtime has
  // executed any task: KPI zeros, an empty chart/heatmap, the agent/model
  // breakdown tabs, and the daily table toggle all stay discoverable instead
  // of collapsing the whole section into a one-line empty state.
  const current = sliceRowsByRange(rows, days, tz, 0);
  const previous = sliceRowsByRange(rows, days, tz, 1);
  const totals = summarize(current);
  const prevTotals = summarize(previous);
  const taskDelta = pctChange(totals.tasks, prevTotals.tasks);
  const locales = i18n.resolvedLanguage ?? i18n.language;
  const formatNumber = (n: number) =>
    new Intl.NumberFormat(locales, { maximumFractionDigits: 1 }).format(n);

  return (
    <div className="space-y-5">
      <p className="rounded-lg border bg-muted/20 px-3 py-2 text-caption text-muted-foreground">
        {t(($) => $.usage.activity_caption)}
      </p>

      <div className="flex flex-wrap items-center justify-end gap-3">
        <span className="text-caption uppercase tracking-wider text-muted-foreground">
          {t(($) => $.usage.period_label)}
        </span>
        <Segmented
          label={t(($) => $.usage.period_label)}
          value={days}
          onChange={setDays}
          options={PERIODS.map((r) => ({ label: r.label, value: r.days }))}
        />
      </div>

      <div className="grid grid-cols-1 divide-y rounded-lg border bg-card sm:grid-cols-3 sm:divide-x sm:divide-y-0">
        <KpiCard
          label={t(($) => $.usage.activity_kpi_tasks_label, { days })}
          value={
            <CompactNumberFlow
              value={totals.tasks}
              locales={locales}
              aria-label={String(totals.tasks)}
            />
          }
          hint={
            taskDelta == null ? undefined : (
              <span
                className={
                  taskDelta > 0
                    ? "text-warning"
                    : taskDelta < 0
                      ? "text-success"
                      : ""
                }
              >
                {t(($) => $.usage.activity_kpi_tasks_delta, {
                  sign: taskDelta > 0 ? "+" : "",
                  pct: taskDelta,
                })}
              </span>
            )
          }
        />
        <KpiCard
          label={t(($) => $.usage.activity_kpi_days_label)}
          value={formatNumber(totals.activeDays)}
          hint={t(($) => $.usage.activity_kpi_days_hint, {
            total: formatNumber(totals.tasks),
          })}
        />
        <KpiCard
          label={t(($) => $.usage.activity_kpi_duration_label, { days })}
          value={formatDuration(totals.durationSeconds)}
          hint={t(($) => $.usage.activity_kpi_duration_hint, {
            avg: formatDuration(
              totals.activeDays > 0
                ? totals.durationSeconds / totals.activeDays
                : 0,
            ),
          })}
        />
      </div>

      <WhenChart rows={rows} filtered={current} days={days} tz={tz} />

      <ActivityByBlock rows={current} agents={agents} />

      <FoldedDailyTable rows={current} agents={agents} />
    </div>
  );
}

const activityChartConfig = {
  value: { label: "Value", color: "var(--chart-1)" },
} satisfies ChartConfig;

type ActivityMetric = "tasks" | "duration";

function WhenChart({
  rows,
  filtered,
  days,
  tz,
}: {
  rows: RuntimeTaskUsageDaily[];
  filtered: RuntimeTaskUsageDaily[];
  days: TimeRange;
  tz: string;
}) {
  const { t, i18n } = useT("runtimes");
  const locales = i18n.resolvedLanguage ?? i18n.language;
  const allowedDims = dimsForDays(days);
  const [dim, setDim] = useState<Dim>("daily");
  const effectiveDim: Dim = allowedDims.includes(dim) ? dim : allowedDims[0]!;
  const [showHeatmap, setShowHeatmap] = useState(false);
  const [metric, setMetric] = useState<ActivityMetric>("tasks");

  const dailyData = useMemo(
    () => buildDailySeries(filtered, days, tz, metric),
    [filtered, days, tz, metric],
  );
  const weeklyData = useMemo(
    () => buildWeeklySeries(filtered, days, tz, metric),
    [filtered, days, tz, metric],
  );
  const heatValues = useMemo(
    () => sumTasksByDate(rows),
    [rows],
  );
  const formatNumber = (n: number) =>
    new Intl.NumberFormat(locales, { maximumFractionDigits: 1 }).format(n);
  const formatCount = (n: number) =>
    t(($) => $.usage.activity_count_value, { value: formatNumber(n) });

  const data = effectiveDim === "daily" ? dailyData : weeklyData;
  const total = data.reduce((sum, d) => sum + d.value, 0);

  return (
    <div className="rounded-lg border bg-card p-4">
      <div className="mb-3 flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-3">
          <h4 className="text-body font-semibold">
            {t(($) => $.usage.when_title)}
          </h4>
          {!showHeatmap && (
            <>
              <Segmented
                label={t(($) => $.usage.activity_metric_label)}
                value={metric}
                onChange={setMetric}
                options={
                  [
                    {
                      label: t(($) => $.usage.activity_metric_tasks),
                      value: "tasks",
                    },
                    {
                      label: t(($) => $.usage.activity_metric_duration),
                      value: "duration",
                    },
                  ] as const
                }
              />
              <DimSegmented
                allowedDims={allowedDims}
                value={effectiveDim}
                onChange={setDim}
              />
            </>
          )}
          <button
            type="button"
            onClick={() => setShowHeatmap((v) => !v)}
            className={`rounded-md border px-2.5 py-1 text-caption font-medium transition-colors ${
              showHeatmap
                ? "border-foreground bg-foreground text-background"
                : "border-border text-muted-foreground hover:text-foreground"
            }`}
            aria-pressed={showHeatmap}
          >
            {t(($) => $.usage.when_tab_heatmap)}
          </button>
        </div>
        {!showHeatmap && (
          <div className="flex items-center gap-3 text-caption text-muted-foreground">
            <span className="inline-flex items-center gap-1.5">
              <span
                className="h-2 w-2 rounded-sm"
                style={{ background: "var(--color-chart-1)" }}
              />
              {metric === "tasks"
                ? t(($) => $.usage.activity_metric_tasks)
                : t(($) => $.usage.activity_metric_duration)}
            </span>
          </div>
        )}
      </div>

      {showHeatmap && (
        <p className="mb-2 text-center text-caption text-muted-foreground">
          {t(($) => $.usage.activity_heatmap_caption)}
        </p>
      )}

      <div className="min-h-[260px]">
        {showHeatmap ? (
          <ActivityHeatmap
            tz={tz}
            valueByDate={heatValues}
            formatValue={formatCount}
          />
        ) : total === 0 ? (
          <p className="flex aspect-[3/1] items-center justify-center rounded-md border border-dashed bg-muted/20 text-caption text-muted-foreground">
            {t(($) => $.usage.activity_chart_empty)}
          </p>
        ) : (
          <ActivityBarChart
            data={data}
            metric={metric}
            formatDuration={formatDuration}
            formatCount={formatCount}
          />
        )}
      </div>
    </div>
  );
}

interface ActivityChartPoint {
  key: string;
  label: string;
  value: number;
  tasks: number;
  durationSeconds: number;
  partial?: boolean;
  daysCovered?: number;
  rangeLabel?: string;
}

function ActivityBarChart({
  data,
  metric,
  formatDuration: fmtDuration,
  formatCount,
}: {
  data: ActivityChartPoint[];
  metric: ActivityMetric;
  formatDuration: (seconds: number) => string;
  formatCount: (n: number) => string;
}) {
  const { t } = useT("runtimes");
  return (
    <ChartContainer config={activityChartConfig} className="aspect-[3/1] w-full">
      <BarChart data={data} margin={{ left: 0, right: 0, top: 4, bottom: 0 }}>
        <CartesianGrid vertical={false} />
        <XAxis
          dataKey="label"
          tickLine={false}
          axisLine={false}
          tickMargin={8}
          interval="preserveStartEnd"
        />
        <YAxis
          tickLine={false}
          axisLine={false}
          tickMargin={8}
          tickFormatter={(v: number) =>
            metric === "tasks"
              ? String(Math.round(v))
              : fmtDuration(v * 60)
          }
          width="auto"
        />
        <ChartTooltip
          content={
            <ChartTooltipContent
              labelFormatter={(_label, payload) => {
                const row = payload[0]?.payload as ActivityChartPoint | undefined;
                if (!row) return "";
                const head = row.rangeLabel ?? row.label;
                return row.partial
                  ? t(($) => $.usage.weekly_partial_label, {
                      range: head,
                      covered: row.daysCovered ?? 0,
                    })
                  : head;
              }}
              formatter={(value) => {
                const numeric = typeof value === "number" ? value : 0;
                return metric === "tasks"
                  ? formatCount(numeric)
                  : fmtDuration(numeric * 60);
              }}
            />
          }
        />
        <Bar dataKey="value" fill="var(--color-value)" radius={[3, 3, 0, 0]}>
          {data.map((d) => (
            <Cell key={d.key} fillOpacity={d.partial ? 0.5 : 1} />
          ))}
        </Bar>
      </BarChart>
    </ChartContainer>
  );
}

function ActivityByBlock({
  rows,
  agents,
}: {
  rows: RuntimeTaskUsageDaily[];
  agents: { id: string; name: string }[];
}) {
  const { t } = useT("runtimes");
  const [tab, setTab] = useState<"agent" | "model">("agent");
  const byAgent = useMemo(() => groupByAgent(rows), [rows]);
  const byModel = useMemo(() => groupByModel(rows), [rows]);
  const list = tab === "agent" ? byAgent : byModel;

  return (
    <div className="rounded-lg border bg-card p-4">
      <div className="flex flex-wrap items-center justify-between gap-3 border-b pb-3">
        <div className="flex items-center gap-3">
          <h4 className="text-body font-semibold">
            {tab === "agent"
              ? t(($) => $.usage.cost_by_title_agent)
              : t(($) => $.usage.cost_by_title_model)}
          </h4>
          <Segmented
            label={t(($) => $.usage.cost_by_label)}
            value={tab}
            onChange={setTab}
            options={
              [
                {
                  label: t(($) => $.usage.cost_by_tab_agent),
                  value: "agent",
                },
                {
                  label: t(($) => $.usage.cost_by_tab_model),
                  value: "model",
                },
              ] as const
            }
          />
        </div>
        <span className="text-caption text-muted-foreground">
          {tab === "agent"
            ? t(($) => $.usage.cost_by_caption_agent, {
                count: byAgent.length,
              })
            : t(($) => $.usage.cost_by_caption_model, {
                count: byModel.length,
              })}
        </span>
      </div>
      <div className="pt-4">
        {list.length === 0 ? (
          <p className="py-4 text-center text-caption text-muted-foreground">
            {t(($) => $.usage.activity_chart_empty)}
          </p>
        ) : (
          <div className="space-y-2">
            {list.map((row) => {
              const maxTasks = list.reduce(
                (m, r) => Math.max(m, r.tasks),
                0,
              );
              const pct = maxTasks > 0 ? (row.tasks / maxTasks) * 100 : 0;
              const agent = agents.find((a) => a.id === row.key);
              return (
                <div
                  key={row.key}
                  className="grid grid-cols-[minmax(0,1fr)_minmax(0,2fr)_5rem_6rem] items-center gap-3 py-1"
                >
                  <div className="min-w-0">
                    {tab === "agent" ? (
                      <div className="flex min-w-0 items-center gap-2">
                        <ActorAvatar
                          actorType="agent"
                          actorId={row.key}
                          size="md"
                          enableHoverCard
                        />
                        <span className="cursor-pointer truncate text-body font-medium">
                          {agent?.name ?? row.key}
                        </span>
                      </div>
                    ) : (
                      <span className="block truncate font-mono text-caption text-foreground">
                        {row.key || "—"}
                      </span>
                    )}
                  </div>
                  <div className="relative h-2 overflow-hidden rounded-full bg-muted">
                    <div
                      className="h-full rounded-full bg-chart-1 transition-[width] duration-200 ease-ui-out motion-reduce:transition-none"
                      style={{ width: `${pct}%` }}
                    />
                  </div>
                  <div className="text-right text-caption tabular-nums text-muted-foreground">
                    {t(($) => $.usage.activity_count_value, {
                      value: row.tasks,
                    })}
                  </div>
                  <div className="text-right text-body font-medium tabular-nums">
                    {formatDuration(row.durationSeconds)}
                  </div>
                </div>
              );
            })}
          </div>
        )}
      </div>
    </div>
  );
}

function FoldedDailyTable({
  rows,
  agents,
}: {
  rows: RuntimeTaskUsageDaily[];
  agents: { id: string; name: string }[];
}) {
  const { t } = useT("runtimes");
  const [open, setOpen] = useState(false);
  const agentName = (id: string) =>
    agents.find((a) => a.id === id)?.name ?? id;
  return (
    <Collapsible open={open} onOpenChange={setOpen} className="border-t pt-3">
      <CollapsibleTrigger className="inline-flex cursor-pointer items-center gap-1 rounded-xs text-caption text-muted-foreground transition-colors hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring">
        <ChevronRight
          className={cn(
            "h-3 w-3 transition-transform duration-150 ease-ui-out motion-reduce:transition-none",
            open && "rotate-90",
          )}
          aria-hidden="true"
        />
        {t(($) => $.usage.daily_breakdown_toggle)}
      </CollapsibleTrigger>
      <CollapsibleContent>
        <div className="mt-3 rounded-md border p-4">
          <div className="rounded-lg border">
            <div className="grid grid-cols-[100px_minmax(0,1fr)_minmax(0,1fr)_70px_80px] gap-2 border-b px-3 py-2 text-caption font-medium text-muted-foreground">
              <div>{t(($) => $.usage.table_date)}</div>
              <div>{t(($) => $.usage.activity_table_agent)}</div>
              <div>{t(($) => $.usage.table_model)}</div>
              <div className="text-right">
                {t(($) => $.usage.activity_table_tasks)}
              </div>
              <div className="text-right">
                {t(($) => $.usage.activity_table_duration)}
              </div>
            </div>
            {rows.length === 0 ? (
              <p className="px-3 py-6 text-center text-caption text-muted-foreground">
                {t(($) => $.usage.activity_chart_empty)}
              </p>
            ) : (
              <div className="max-h-64 divide-y overflow-y-auto">
                {rows.map((row, i) => (
                  <div
                    key={`${row.date}-${row.agent_id}-${row.model}-${i}`}
                    className="grid grid-cols-[100px_minmax(0,1fr)_minmax(0,1fr)_70px_80px] gap-2 px-3 py-1.5 text-caption"
                  >
                    <div className="text-muted-foreground">{row.date}</div>
                    <div className="truncate">{agentName(row.agent_id)}</div>
                    <div className="truncate font-mono">
                      {row.model || "—"}
                    </div>
                    <div className="text-right tabular-nums">
                      {row.task_count}
                    </div>
                    <div className="text-right tabular-nums">
                      {formatDuration(row.duration_seconds)}
                    </div>
                  </div>
                ))}
              </div>
            )}
          </div>
        </div>
      </CollapsibleContent>
    </Collapsible>
  );
}

// ---- aggregation helpers ----

interface ActivityTotals {
  tasks: number;
  durationSeconds: number;
  activeDays: number;
}

function summarize(rows: RuntimeTaskUsageDaily[]): ActivityTotals {
  const dates = new Set<string>();
  let tasks = 0;
  let durationSeconds = 0;
  for (const r of rows) {
    dates.add(r.date);
    tasks += r.task_count;
    durationSeconds += r.duration_seconds;
  }
  return { tasks, durationSeconds, activeDays: dates.size };
}

function sliceRowsByRange(
  rows: RuntimeTaskUsageDaily[],
  days: TimeRange,
  tz: string,
  offsetPeriods: number,
): RuntimeTaskUsageDaily[] {
  const today = todayIso(tz);
  const to = addDaysIso(today, -offsetPeriods * days);
  const from = addDaysIso(to, -(days - 1));
  return rows.filter((r) => r.date >= from && r.date <= to);
}

function sumTasksByDate(rows: RuntimeTaskUsageDaily[]): Record<string, number> {
  const map: Record<string, number> = {};
  for (const r of rows) {
    map[r.date] = (map[r.date] ?? 0) + r.task_count;
  }
  return map;
}

function pickValue(
  tasks: number,
  durationSeconds: number,
  metric: ActivityMetric,
): number {
  return metric === "tasks" ? tasks : durationSeconds / 60;
}

function buildDailySeries(
  rows: RuntimeTaskUsageDaily[],
  days: TimeRange,
  tz: string,
  metric: ActivityMetric,
): ActivityChartPoint[] {
  const today = todayIso(tz);
  const start = addDaysIso(today, -(days - 1));
  const byDate = new Map<string, { tasks: number; durationSeconds: number }>();
  for (const r of rows) {
    const cur = byDate.get(r.date) ?? { tasks: 0, durationSeconds: 0 };
    cur.tasks += r.task_count;
    cur.durationSeconds += r.duration_seconds;
    byDate.set(r.date, cur);
  }
  const out: ActivityChartPoint[] = [];
  for (let i = 0; i < days; i++) {
    const date = addDaysIso(start, i);
    const bucket = byDate.get(date) ?? { tasks: 0, durationSeconds: 0 };
    out.push({
      key: date,
      label: date.slice(5).replace("-", "/"),
      value: pickValue(bucket.tasks, bucket.durationSeconds, metric),
      tasks: bucket.tasks,
      durationSeconds: bucket.durationSeconds,
    });
  }
  return out;
}

function buildWeeklySeries(
  rows: RuntimeTaskUsageDaily[],
  days: TimeRange,
  tz: string,
  metric: ActivityMetric,
): ActivityChartPoint[] {
  const today = todayIso(tz);
  const thisWeekStart = weekStartIso(today);
  const weekCount = Math.max(1, Math.ceil(days / 7));
  const out: ActivityChartPoint[] = [];
  for (let i = weekCount - 1; i >= 0; i--) {
    const weekStart = addDaysIso(thisWeekStart, -i * 7);
    const weekEnd = addDaysIso(weekStart, 6);
    const bucket = rows.filter(
      (r) => r.date >= weekStart && r.date <= weekEnd,
    );
    const tasks = bucket.reduce((s, r) => s + r.task_count, 0);
    const durationSeconds = bucket.reduce(
      (s, r) => s + r.duration_seconds,
      0,
    );
    const partial = today >= weekStart && today <= weekEnd;
    let daysCovered = 7;
    if (partial) {
      const [ty, tm, td] = today.split("-").map(Number);
      const [wy, wm, wd] = weekStart.split("-").map(Number);
      const t = Date.UTC(ty ?? 1970, (tm ?? 1) - 1, td ?? 1);
      const w = Date.UTC(wy ?? 1970, (wm ?? 1) - 1, wd ?? 1);
      daysCovered = Math.round((t - w) / 86_400_000) + 1;
    }
    out.push({
      key: weekStart,
      label: weekStart.slice(5).replace("-", "/"),
      rangeLabel: `${formatShortDate(weekStart)} – ${formatShortDate(weekEnd)}`,
      value: pickValue(tasks, durationSeconds, metric),
      tasks,
      durationSeconds,
      partial,
      daysCovered,
    });
  }
  return out;
}

interface ActivityByRow {
  key: string;
  tasks: number;
  durationSeconds: number;
}

function groupByAgent(rows: RuntimeTaskUsageDaily[]): ActivityByRow[] {
  const map = new Map<string, ActivityByRow>();
  for (const r of rows) {
    const cur = map.get(r.agent_id) ?? {
      key: r.agent_id,
      tasks: 0,
      durationSeconds: 0,
    };
    cur.tasks += r.task_count;
    cur.durationSeconds += r.duration_seconds;
    map.set(r.agent_id, cur);
  }
  return [...map.values()].sort((a, b) => b.tasks - a.tasks);
}

function groupByModel(rows: RuntimeTaskUsageDaily[]): ActivityByRow[] {
  const map = new Map<string, ActivityByRow>();
  for (const r of rows) {
    const key = r.model || "—";
    const cur = map.get(key) ?? { key, tasks: 0, durationSeconds: 0 };
    cur.tasks += r.task_count;
    cur.durationSeconds += r.duration_seconds;
    map.set(key, cur);
  }
  return [...map.values()].sort((a, b) => b.tasks - a.tasks);
}

function formatDuration(totalSeconds: number): string {
  const seconds = Math.max(0, Math.round(totalSeconds));
  if (seconds < 60) return `${seconds}s`;
  const hours = Math.floor(seconds / 3600);
  const minutes = Math.floor((seconds % 3600) / 60);
  if (hours > 0) {
    return minutes > 0 ? `${hours}h ${minutes}m` : `${hours}h`;
  }
  return `${minutes}m`;
}