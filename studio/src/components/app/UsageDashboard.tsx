import React, { useMemo, useState } from "react";
import { Bar, BarChart, CartesianGrid, ResponsiveContainer, Tooltip as RTooltip, XAxis, YAxis } from "recharts";
import { BarChart3, Coins, Activity, Download, RefreshCw, Zap } from "lucide-react";
import type { UsagePoint } from "@yaaf-ai/react";
import { useAccounts, useUsageSeries } from "../../api/hooks";
import { Button, Card, CardHeader, EmptyState, Segmented, Skeleton, StatTile } from "../../ui";
import { DATA_PALETTE, HARNESS_LABEL, OTHER_COLOR, compactNum, num, usd } from "../../lib/format";
import { useAgentNames } from "./common";
import { ErrorState, RefreshError } from "./ErrorState";

const csvCell = (v: string | number) => {
  const t = String(v);
  return /[",\n]/.test(t) ? `"${t.replace(/"/g, '""')}"` : t;
};

/** Builds a CSV in the browser and downloads it (no server round trip). */
function downloadCsv(filename: string, header: string[], rows: (string | number)[][]) {
  const text = [header, ...rows].map((r) => r.map(csvCell).join(",")).join("\n") + "\n";
  const url = URL.createObjectURL(new Blob([text], { type: "text/csv;charset=utf-8" }));
  const a = document.createElement("a");
  a.href = url;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

type Range = "24h" | "7d" | "30d";
type Metric = "cost" | "tokens" | "runs";
type GroupBy = "agent" | "account" | "harness" | "model" | "cluster";

const RANGE: Record<Range, { ms: number; bucket: "hour" | "day"; step: number }> = {
  "24h": { ms: 24 * 3600e3, bucket: "hour", step: 3600e3 },
  "7d": { ms: 7 * 24 * 3600e3, bucket: "day", step: 24 * 3600e3 },
  "30d": { ms: 30 * 24 * 3600e3, bucket: "day", step: 24 * 3600e3 },
};
const MAX_SERIES = 7;

const metricOf = (p: UsagePoint, m: Metric) => (m === "cost" ? p.estimatedCostUsd : m === "tokens" ? p.inputTokens + p.outputTokens : p.runs);
const fmt = (v: number, m: Metric) => (m === "cost" ? usd(v) : m === "tokens" ? compactNum(v) : num(v));

/** Usage over time, stacked by a dimension, with totals and a table view. */
export const UsageDashboard: React.FC<{ agentId?: string; accountId?: string }> = ({ agentId, accountId }) => {
  const [range, setRange] = useState<Range>("7d");
  const [metric, setMetric] = useState<Metric>("cost");
  const [groupBy, setGroupBy] = useState<GroupBy>(agentId ? "harness" : "agent");
  const names = useAgentNames();
  const cfg = RANGE[range];
  // "Now" is state, refreshed when the range changes and on Refresh, so the window doesn't stay
  // anchored to when the page was first opened.
  const [now, setNow] = useState(() => Date.now());
  const changeRange = (r: Range) => {
    setNow(Date.now());
    setRange(r);
  };
  const since = useMemo(() => new Date(Math.floor((now - cfg.ms) / cfg.step) * cfg.step).toISOString(), [cfg, now]);
  const series = useUsageSeries({ groupBy, bucket: cfg.bucket, since, agentId, accountId });
  const accounts = useAccounts({ limit: 500 });

  const label = (key: string) =>
    groupBy === "agent"
      ? names[key] ?? key
      : groupBy === "account"
        ? accounts.data?.items.find((a) => a.id === key)?.name || key || "No account"
        : groupBy === "harness" ? HARNESS_LABEL[key] ?? key : key || "Automatic";

  const { rows, keys, totals, colors } = useMemo(() => {
    const points = series.data ?? [];
    const totalsByKey = new Map<string, { runs: number; input: number; output: number; cost: number }>();
    for (const p of points) {
      const t = totalsByKey.get(p.key) ?? { runs: 0, input: 0, output: 0, cost: 0 };
      t.runs += p.runs;
      t.input += p.inputTokens;
      t.output += p.outputTokens;
      t.cost += p.estimatedCostUsd;
      totalsByKey.set(p.key, t);
    }
    // Colour follows the entity: keys sorted by name get fixed slots; overflow folds into "Other".
    const all = [...totalsByKey.keys()].sort();
    const ranked = [...all].sort((a, b) => metricOf2(totalsByKey.get(b)!, metric) - metricOf2(totalsByKey.get(a)!, metric));
    const kept = new Set(ranked.slice(0, MAX_SERIES));
    const keys = all.filter((k) => kept.has(k));
    const hasOther = all.length > keys.length;
    const colors: Record<string, string> = {};
    keys.forEach((k, i) => (colors[k] = DATA_PALETTE[i]));
    if (hasOther) colors.__other = OTHER_COLOR;

    const byBucket = new Map<number, Record<string, number>>();
    const start = new Date(since).getTime();
    for (let t = start; t <= Math.max(now, Date.now()); t += cfg.step) byBucket.set(t, {});
    for (const p of points) {
      const t = Math.floor(new Date(p.bucket).getTime() / cfg.step) * cfg.step;
      const row = byBucket.get(t) ?? {};
      const k = kept.has(p.key) ? p.key : "__other";
      row[k] = (row[k] ?? 0) + metricOf(p, metric);
      byBucket.set(t, row);
    }
    const rows = [...byBucket.entries()].sort((a, b) => a[0] - b[0]).map(([t, r]) => ({ t, ...r }));
    return { rows, keys: hasOther ? [...keys, "__other"] : keys, totals: totalsByKey, colors };
  }, [series.data, metric, since, cfg.step, now]);

  const exportCsv = () => {
    const points = [...(series.data ?? [])].sort((a, b) => a.bucket.localeCompare(b.bucket) || a.key.localeCompare(b.key));
    downloadCsv(
      `yaaf-usage-${groupBy}-${range}${agentId ? `-${agentId}` : ""}${accountId ? `-${accountId}` : ""}.csv`,
      ["bucket_start", groupBy, `${groupBy}_label`, "runs", "input_tokens", "output_tokens", "estimated_cost_usd"],
      points.map((p) => [p.bucket, p.key, label(p.key), p.runs, p.inputTokens, p.outputTokens, p.estimatedCostUsd]),
    );
  };

  const sum = [...totals.values()].reduce(
    (a, t) => ({ runs: a.runs + t.runs, tokens: a.tokens + t.input + t.output, cost: a.cost + t.cost }),
    { runs: 0, tokens: 0, cost: 0 },
  );
  const tickFmt = (t: number) =>
    new Intl.DateTimeFormat("en", cfg.bucket === "hour" ? { hour: "numeric" } : { month: "short", day: "numeric" }).format(new Date(t));

  return (
    <div className="flex flex-col gap-6">
      <div className="flex flex-wrap items-center gap-3" role="group" aria-label="Usage filters">
        <Segmented label="Time range" value={range} onChange={changeRange} options={[{ value: "24h", label: "24 hours" }, { value: "7d", label: "7 days" }, { value: "30d", label: "30 days" }]} />
        <Segmented label="Metric" value={metric} onChange={setMetric} options={[{ value: "cost", label: "Cost" }, { value: "tokens", label: "Tokens" }, { value: "runs", label: "Runs" }]} />
        <Segmented
          label="Group by"
          value={groupBy}
          onChange={setGroupBy}
          options={[
            ...(agentId ? [] : [{ value: "agent" as const, label: "Agent" }]),
            ...(accountId || !accounts.data?.total ? [] : [{ value: "account" as const, label: "Account" }]),
            { value: "harness", label: "Harness" },
            { value: "model", label: "Model" },
            { value: "cluster", label: "Cluster" },
          ]}
        />
        <div className="ml-auto flex items-center gap-2">
          <Button
            size="sm"
            onClick={() => {
              setNow(Date.now());
              void series.refetch();
            }}
            loading={series.isFetching && !series.isPending}
            data-testid="usage-refresh"
          >
            <RefreshCw /> Refresh
          </Button>
          <Button size="sm" onClick={exportCsv} disabled={!series.data?.length} data-testid="usage-export-csv">
            <Download /> Export CSV
          </Button>
        </div>
      </div>
      <RefreshError q={series} what="usage" />

      <div className="grid grid-cols-1 gap-4 sm:grid-cols-3">
        <StatTile label="Estimated cost" icon={<Coins />} value={usd(sum.cost)} hint={`Last ${range}`} data-testid="usage-total-cost" />
        <StatTile label="Tokens" icon={<Zap />} value={compactNum(sum.tokens)} hint={`Last ${range}`} />
        <StatTile label="Runs" icon={<Activity />} value={num(sum.runs)} hint={`Last ${range}`} />
      </div>

      <Card>
        <CardHeader title={`${metric === "cost" ? "Cost" : metric === "tokens" ? "Tokens" : "Runs"} by ${groupBy}`} description="Estimated from list prices. Hover a bar for the breakdown." />
        <div className="px-4 pb-4">
          {series.isPending ? (
            <Skeleton className="h-64" />
          ) : series.isError && !series.data ? (
            <ErrorState error={series.error} what="usage" onRetry={() => void series.refetch()} retrying={series.isFetching} />
          ) : keys.length === 0 ? (
            <EmptyState icon={<BarChart3 />} title="No usage in this range" description="Usage appears once agents answer messages." />
          ) : (
            <>
              <ul className="mb-3 flex flex-wrap gap-x-4 gap-y-1 text-xs text-fg-secondary" aria-label="Legend">
                {keys.map((k) => (
                  <li key={k} className="flex items-center gap-1.5">
                    <span aria-hidden className="size-2.5 rounded-xs" style={{ background: colors[k] }} />
                    {k === "__other" ? "Other" : label(k)}
                  </li>
                ))}
              </ul>
              <div className="h-64" data-testid="usage-chart">
                <ResponsiveContainer width="100%" height="100%">
                  <BarChart data={rows} margin={{ top: 4, right: 4, bottom: 0, left: 0 }} barCategoryGap="20%">
                    <CartesianGrid vertical={false} stroke="var(--yaaf-border-subtle)" />
                    <XAxis dataKey="t" tickFormatter={tickFmt} tick={{ fontSize: 11, fill: "var(--yaaf-text-muted)" }} tickLine={false} axisLine={{ stroke: "var(--yaaf-border-default)" }} minTickGap={24} />
                    <YAxis tickFormatter={(v: number) => fmt(v, metric)} tick={{ fontSize: 11, fill: "var(--yaaf-text-muted)" }} tickLine={false} axisLine={false} width={56} />
                    <RTooltip
                      cursor={{ fill: "var(--yaaf-bg-subtle)" }}
                      content={({ active, payload, label: t }) =>
                        active && payload?.length ? (
                          <div className="rounded-sm border border-line bg-surface px-3 py-2 text-xs shadow-popover">
                            <div className="mb-1 font-medium text-fg">{new Date(Number(t)).toLocaleString()}</div>
                            {[...payload].reverse().map((p) => (
                              <div key={String(p.dataKey)} className="flex items-center gap-2 text-fg-secondary">
                                <span aria-hidden className="size-2 rounded-xs" style={{ background: p.color }} />
                                <span className="flex-1">{p.dataKey === "__other" ? "Other" : label(String(p.dataKey))}</span>
                                <span className="font-mono text-fg">{fmt(Number(p.value), metric)}</span>
                              </div>
                            ))}
                          </div>
                        ) : null
                      }
                    />
                    {keys.map((k, i) => (
                      <Bar
                        key={k}
                        dataKey={k}
                        stackId="usage"
                        fill={colors[k]}
                        stroke="var(--yaaf-bg-surface)"
                        strokeWidth={2}
                        radius={i === keys.length - 1 ? [4, 4, 0, 0] : 0}
                        isAnimationActive={false}
                      />
                    ))}
                  </BarChart>
                </ResponsiveContainer>
              </div>
            </>
          )}
        </div>
      </Card>

      <Card>
        <CardHeader title="Breakdown" />
        <table className="w-full text-[13px]" data-testid="usage-breakdown">
          <thead className="border-b border-line-subtle text-left text-xs text-fg-muted">
            <tr>
              <th className="px-4 py-2 font-medium capitalize">{groupBy}</th>
              <th className="px-4 py-2 text-right font-medium">Runs</th>
              <th className="px-4 py-2 text-right font-medium">Input tokens</th>
              <th className="px-4 py-2 text-right font-medium">Output tokens</th>
              <th className="px-4 py-2 text-right font-medium">Est. cost</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-line-subtle">
            {[...totals.entries()]
              .sort((a, b) => b[1].cost - a[1].cost)
              .map(([k, t]) => (
                <tr key={k}>
                  <td className="px-4 py-2">
                    <span className="flex items-center gap-2">
                      <span aria-hidden className="size-2.5 rounded-xs" style={{ background: colors[k] ?? OTHER_COLOR }} />
                      {label(k)}
                    </span>
                  </td>
                  <td className="px-4 py-2 text-right font-mono tabular-nums">{num(t.runs)}</td>
                  <td className="px-4 py-2 text-right font-mono tabular-nums">{num(t.input)}</td>
                  <td className="px-4 py-2 text-right font-mono tabular-nums">{num(t.output)}</td>
                  <td className="px-4 py-2 text-right font-mono tabular-nums">{usd(t.cost)}</td>
                </tr>
              ))}
            {totals.size === 0 && (
              <tr>
                <td colSpan={5} className="px-4 py-6 text-center text-fg-muted">
                  No usage in this range.
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </Card>
    </div>
  );
};

function metricOf2(t: { runs: number; input: number; output: number; cost: number }, m: Metric) {
  return m === "cost" ? t.cost : m === "tokens" ? t.input + t.output : t.runs;
}
