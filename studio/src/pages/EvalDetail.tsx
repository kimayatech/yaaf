import React, { useState } from "react";
import { Link, useParams } from "@tanstack/react-router";
import { useEval } from "../api/hooks";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { Badge, Card, CardHeader, Segmented, Skeleton } from "../ui";
import { ErrorState } from "../components/app/ErrorState";
import { EvalStatusBadge, EvalSummaryTable } from "../components/app/evals";
import { useAgentNames } from "../components/app/common";
import { duration, relativeTime, usd } from "../lib/format";

export const EvalDetailPage: React.FC = () => {
  const { evalId } = useParams({ from: "/shell/evals/$evalId" });
  const q = useEval(evalId);
  const names = useAgentNames();
  const [filter, setFilter] = useState<"all" | "failing">("all");
  if (q.isPending)
    return (
      <div className="p-6">
        <Skeleton className="h-64" />
      </div>
    );
  if (q.isError || !q.data) return <ErrorState error={q.error} what="this eval" onRetry={() => void q.refetch()} retrying={q.isFetching} />;
  const ev = q.data;
  const results = (ev.results ?? []).filter((r) => filter === "all" || r.status !== "passed");
  const done = ev.results?.length ?? 0;
  const total = (ev.cases?.length ?? 0) * ev.targets.length;
  return (
    <Page>
      <PageHeader
        crumbs={[{ label: "Evals", to: "/evals" }, { label: ev.name || ev.id }]}
        title={ev.name || ev.id}
        meta={<EvalStatusBadge status={ev.status} />}
        description={
          <>
            <Link to="/agents/$agentId/evals" params={{ agentId: ev.agentId }} className="text-accent-text hover:underline">
              {names[ev.agentId] ?? ev.agentId}
            </Link>{" "}
            · started {relativeTime(ev.createdAt)} · {ev.cases?.length ?? 0} cases × {ev.targets.length} targets
            {ev.status === "running" ? ` · ${done}/${total} done` : ""}
          </>
        }
      />
      <PageBody wide>
        {ev.error && (
          <p role="alert" className="rounded-sm border border-danger/40 bg-danger-subtle px-3 py-2 text-[13px] text-fg">
            {ev.error}
          </p>
        )}
        <EvalSummaryTable ev={ev} />
        <Card>
          <CardHeader
            title="Results"
            actions={
              <Segmented
                label="Filter results"
                value={filter}
                onChange={(v) => setFilter(v as "all" | "failing")}
                options={[
                  { value: "all", label: "All" },
                  { value: "failing", label: "Not passing" },
                ]}
              />
            }
          />
          <table className="w-full text-[13px]" data-testid="eval-results">
            <thead className="border-b border-line-subtle text-left text-xs text-fg-muted">
              <tr>
                <th className="px-4 py-2 font-medium">Case</th>
                <th className="px-4 py-2 font-medium">Target</th>
                <th className="px-4 py-2 font-medium">Result</th>
                <th className="px-4 py-2 font-medium">Answer</th>
                <th className="px-4 py-2 text-right font-medium">Latency</th>
                <th className="px-4 py-2 text-right font-medium">Cost</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-line-subtle">
              {results.length === 0 && (
                <tr>
                  <td colSpan={6} className="px-4 py-8 text-center text-fg-muted">
                    {ev.status === "running" ? "Results appear as cases finish." : "Nothing to show."}
                  </td>
                </tr>
              )}
              {results.map((r) => {
                const c = ev.cases?.[r.case];
                return (
                  <tr key={`${r.target}-${r.case}`} className="align-top" data-testid="eval-result-row">
                    <td className="max-w-[260px] px-4 py-2.5">
                      <div className="font-medium text-fg">{c?.name || `Case ${r.case + 1}`}</div>
                      <div className="line-clamp-2 text-xs text-fg-muted">{c?.input}</div>
                    </td>
                    <td className="px-4 py-2.5 text-xs text-fg-secondary">{ev.summary[r.target]?.label}</td>
                    <td className="px-4 py-2.5">
                      <Badge tone={r.status === "passed" ? "success" : r.status === "failed" ? "danger" : "warning"}>{r.status}</Badge>
                      {r.failures?.map((f) => (
                        <div key={f} className="mt-1 text-xs text-danger">
                          {f}
                        </div>
                      ))}
                    </td>
                    <td className="max-w-[420px] px-4 py-2.5">
                      <div className="line-clamp-3 whitespace-pre-wrap text-xs text-fg-secondary">{r.output || "—"}</div>
                      {r.runId && (
                        <Link to="/runs/$runId" params={{ runId: r.runId }} className="text-xs text-accent-text hover:underline">
                          View trace
                        </Link>
                      )}
                    </td>
                    <td className="px-4 py-2.5 text-right tabular-nums">{duration(r.latencyMs)}</td>
                    <td className="px-4 py-2.5 text-right tabular-nums">{usd(r.costUsd)}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </Card>
      </PageBody>
    </Page>
  );
};
