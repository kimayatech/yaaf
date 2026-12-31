import React, { useState } from "react";
import { Link, useParams } from "@tanstack/react-router";
import { AlertTriangle, ListTree, Rows3 } from "lucide-react";
import { useCancelRun, useRun, useRunEvents } from "../api/hooks";
import { useCan } from "../auth";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { Button, Card, CardBody, CardHeader, CopyButton, HarnessBadge, KeyValue, Segmented, Skeleton, StatTile } from "../ui";
import { dateTime, duration, num, shortId, usd } from "../lib/format";
import { AccountLink } from "../components/app/accounts";
import { AgentLink, RunStatusBadge, useAgentNames } from "../components/app/common";
import { TraceList } from "../components/app/Trace";
import { Waterfall } from "../components/app/Waterfall";
import { ErrorBanner, ErrorState } from "../components/app/ErrorState";
import { isNotFound } from "../lib/errors";

export const RunDetailPage: React.FC = () => {
  const { runId } = useParams({ from: "/shell/runs/$runId" });
  const run = useRun(runId);
  const events = useRunEvents(runId, run.data?.status);
  const names = useAgentNames();
  const cancel = useCancelRun();
  const canStop = useCan()("developer");
  const [traceView, setTraceView] = useState<"waterfall" | "events">("waterfall");

  const r = run.data;
  // Only a failed load with no data to show replaces the page. "Not found" is shown only when the API said 404.
  if (!r && run.isError) {
    return (
      <div className="flex h-full items-center justify-center">
        <ErrorState
          error={run.error}
          what="this run"
          onRetry={isNotFound(run.error) ? undefined : () => void run.refetch()}
          retrying={run.isFetching}
          action={
            isNotFound(run.error) ? (
              <Button asChild>
                <Link to="/runs">Back to runs</Link>
              </Button>
            ) : undefined
          }
        />
      </div>
    );
  }
  return (
    <Page>
      <PageHeader
        crumbs={[{ label: "Runs", to: "/runs" }, { label: shortId(runId) }]}
        title={r?.prompt ? (r.prompt.length > 80 ? r.prompt.slice(0, 80) + "…" : r.prompt) : "Run"}
        meta={r ? <RunStatusBadge status={r.status} /> : null}
        actions={
          r ? (
            <>
              {r.status === "running" && canStop && (
                <Button data-testid="run-stop" loading={cancel.isPending} onClick={() => cancel.mutate(r.id)}>
                  Stop run
                </Button>
              )}
              <Button asChild>
                <Link to="/threads/$threadId" params={{ threadId: r.threadId }}>
                  Open thread
                </Link>
              </Button>
            </>
          ) : null
        }
      />
      <PageBody wide>
        {!r ? (
          <Skeleton className="h-96" />
        ) : (
          <>
            {run.isError && <ErrorBanner error={run.error} what="this run" onRetry={() => void run.refetch()} />}
            {events.isError && <ErrorBanner error={events.error} what="the run's events" onRetry={() => void events.refetch()} />}
            {cancel.isError && (
              <div role="alert" data-testid="run-stop-error" className="rounded-sm border border-danger/30 bg-danger-subtle px-3 py-2.5 text-[13px] text-danger">
                The run couldn't be stopped: {cancel.error instanceof Error ? cancel.error.message : String(cancel.error)}
              </div>
            )}
            {r.status === "failed" && r.error && (
              <div role="alert" className="flex gap-2 rounded-sm border border-danger/30 bg-danger-subtle px-3 py-2.5 text-[13px] text-danger">
                <AlertTriangle className="mt-0.5 size-4 shrink-0" />
                <span className="font-mono text-xs">{r.error}</span>
              </div>
            )}
            <div className="grid grid-cols-2 gap-4 lg:grid-cols-4">
              <StatTile label="Duration" value={duration(r.durationMs)} />
              <StatTile label="Input tokens" value={num(r.inputTokens)} />
              <StatTile label="Output tokens" value={num(r.outputTokens)} />
              <StatTile label="Estimated cost" value={usd(r.costUsd)} />
            </div>
            <div className="grid gap-6 lg:grid-cols-[1fr_360px]">
              <Card className="flex h-[65vh] min-w-0 flex-col">
                <CardHeader
                  title="Trace"
                  description={
                    traceView === "waterfall"
                      ? "Time spent in model output, each tool call and each approval, from the run's first event."
                      : "Model calls, tool calls, approvals and handoffs, in order."
                  }
                  actions={
                    <Segmented
                      label="Trace view"
                      value={traceView}
                      onChange={setTraceView}
                      options={[
                        { value: "waterfall", label: "Waterfall", icon: <ListTree />, testId: "trace-view-waterfall" },
                        { value: "events", label: "Events", icon: <Rows3 />, testId: "trace-view-events" },
                      ]}
                    />
                  }
                />
                {traceView === "waterfall" ? (
                  <Waterfall events={events.data ?? []} className="min-h-0 flex-1" />
                ) : (
                  <TraceList events={events.data ?? []} className="min-h-0 flex-1" />
                )}
              </Card>
              <div className="flex flex-col gap-6">
                <Card>
                  <CardHeader title="Details" />
                  <CardBody>
                    <KeyValue
                      items={[
                        [
                          "Run ID",
                          <span className="flex items-center gap-1.5 font-mono text-xs">
                            {shortId(r.id)} <CopyButton value={r.id} label="Copy run ID" />
                          </span>,
                        ],
                        ["Agent", <span className="flex items-center gap-1.5"><AgentLink id={r.agentId} names={names} />{r.version ? <span className="font-mono text-xs text-fg-muted">v{r.version}</span> : null}</span>],
                        ["Harness", <HarnessBadge harness={r.harness} />],
                        ["Model", <span className="font-mono text-xs">{r.model}</span>],
                        ["Cluster", <span className="font-mono text-xs">{r.clusterId || "—"}</span>],
                        ["End user", <span className="font-mono text-xs">{r.endUserId || "—"}</span>],
                        ...(r.accountId ? [["Account", <AccountLink id={r.accountId} />] as [string, React.ReactNode]] : []),
                        ["Started", dateTime(r.createdAt)],
                        ["Finished", r.status === "running" ? "—" : dateTime(r.updatedAt)],
                      ]}
                    />
                  </CardBody>
                </Card>
                {r.finalText && (
                  <Card>
                    <CardHeader title="Final answer" />
                    <CardBody className="whitespace-pre-wrap text-[13px] text-fg-secondary">{r.finalText}</CardBody>
                  </Card>
                )}
              </div>
            </div>
          </>
        )}
      </PageBody>
    </Page>
  );
};
