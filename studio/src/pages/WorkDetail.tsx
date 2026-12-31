import React, { useState } from "react";
import { Link, useParams } from "@tanstack/react-router";
import { ChevronRight, CircleCheck, CircleX, ExternalLink, GitBranch, GitPullRequest } from "lucide-react";
import type { Work, WorkStep, WorkTask } from "@yaaf-ai/react";
import { type WorkChange, useChangeWork, useWork } from "../api/hooks";
import { useCan } from "../auth";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { Badge, Button, Card, CardBody, CardHeader, CopyButton, Dialog, DialogContent, EnvBadge, Field, Input, KeyValue, Skeleton, Textarea, useToast } from "../ui";
import { dateTime, relativeTime, shortId, usd } from "../lib/format";
import { friendlyMessage, isNotFound } from "../lib/errors";
import { AccountLink } from "../components/app/accounts";
import { AgentLink, RunStatusBadge, useAgentNames } from "../components/app/common";
import { ErrorBanner, ErrorState } from "../components/app/ErrorState";
import { WorkStatusBadge } from "../components/app/WorkStatus";

/** Addresses can come from an event that someone else sent, so only web pages become links. */
const WebLink: React.FC<{ url: string; children?: React.ReactNode }> = ({ url, children }) =>
  /^https?:\/\//i.test(url) ? (
    <a href={url} target="_blank" rel="noopener noreferrer" className="inline-flex min-w-0 items-center gap-1 text-accent-text hover:underline">
      <span className="truncate">{children ?? url.replace(/^https?:\/\//i, "")}</span>
      <ExternalLink className="size-3 shrink-0" />
    </a>
  ) : (
    <span className="truncate">{children ?? url}</span>
  );

const TASK: Record<string, "info" | "success" | "danger" | "neutral"> = { running: "info", completed: "success", failed: "danger" };

/** Runs of one task, or of the lead agent, with what the checks said after each. */
const Steps: React.FC<{ steps: WorkStep[] }> = ({ steps }) => (
  <ol className="flex flex-col gap-2">
    {steps.map((s) => (
      <li key={s.id} className="flex flex-col gap-1 rounded-sm border border-line-subtle px-3 py-2 text-xs" data-testid="work-step">
        <span className="flex flex-wrap items-center gap-x-3 gap-y-1 text-fg-muted">
          <RunStatusBadge status={s.status} />
          {s.round ? <span>Try {s.round + 1}</span> : null}
          <span>{relativeTime(s.createdAt)}</span>
          <span>{usd(s.costUsd)}</span>
          {s.runId && (
            <Link to="/runs/$runId" params={{ runId: s.runId }} className="ml-auto text-accent-text hover:underline">
              Open the run
            </Link>
          )}
        </span>
        {s.error && <span className="text-danger">{s.error}</span>}
        {(s.checks ?? []).map((c) => (
          <details key={c.name} className="group" data-testid="work-check">
            <summary className="flex cursor-pointer list-none items-center gap-1.5 text-fg-secondary">
              <ChevronRight className="size-3 text-fg-muted group-open:rotate-90" />
              {c.passed ? <CircleCheck className="size-3.5 text-success" /> : <CircleX className="size-3.5 text-danger" />}
              {c.name} {c.passed ? "passed" : "failed"}
            </summary>
            <pre className="mt-1 max-h-60 overflow-auto rounded-sm bg-subtle p-2 whitespace-pre-wrap text-fg">{c.output}</pre>
          </details>
        ))}
      </li>
    ))}
  </ol>
);

const Task: React.FC<{ task: WorkTask; work: Work; names: Record<string, string> }> = ({ task: t, work: w, names }) => {
  const steps = w.steps.filter((s) => s.taskId === t.id);
  return (
    <details className="group border-b border-line-subtle last:border-b-0" data-testid="work-task" open={t.status === "failed"}>
      <summary className="flex cursor-pointer list-none flex-wrap items-center gap-x-3 gap-y-1 px-4 py-3 text-[13px]">
        <ChevronRight className="size-3.5 text-fg-muted group-open:rotate-90" />
        <span className="min-w-0 flex-1 truncate font-medium text-fg">{t.title}</span>
        <span className="text-xs text-fg-muted">{names[t.agentId] ?? t.agentId}</span>
        <Badge tone={TASK[t.status] ?? "neutral"} dot>
          {t.status}
        </Badge>
      </summary>
      <div className="flex flex-col gap-3 px-4 pb-4 pl-10 text-[13px]">
        <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-fg-muted">
          {t.branch && (
            <span className="inline-flex items-center gap-1 font-mono" title="The branch that its agent can push">
              <GitBranch className="size-3" /> {t.branch} <CopyButton value={t.branch} label="Copy branch" />
            </span>
          )}
          {w.pullRequests
            .filter((p) => p.taskId === t.id)
            .map((p) => (
              <WebLink key={p.url} url={p.url} />
            ))}
          {t.threadId && (
            <Link to="/threads/$threadId" params={{ threadId: t.threadId }} className="text-accent-text hover:underline">
              Open the conversation
            </Link>
          )}
        </div>
        <Text label="Task" text={t.prompt} />
        {t.error && <p className="text-danger">{t.error}</p>}
        {t.result && <Text label="Result" text={t.result} />}
        {steps.length > 0 && <Steps steps={steps} />}
      </div>
    </details>
  );
};

const Text: React.FC<{ label: string; text: string }> = ({ label, text }) => (
  <div className="flex flex-col gap-1">
    <span className="text-xs font-medium text-fg-muted">{label}</span>
    <p className="max-h-80 overflow-auto whitespace-pre-wrap break-words text-fg-secondary">{text}</p>
  </div>
);

export const WorkDetailPage: React.FC = () => {
  const { workId } = useParams({ from: "/shell/work/$workId" });
  const work = useWork(workId);
  const change = useChangeWork(workId);
  const names = useAgentNames();
  const toast = useToast();
  const canChange = useCan()("developer");
  const [text, setText] = useState("");
  const [cost, setCost] = useState<string | null>(null);
  const [cancelling, setCancelling] = useState(false);
  const w = work.data;
  if (!w && work.isError) {
    return (
      <div className="flex h-full items-center justify-center">
        <ErrorState
          error={work.error}
          what="this work"
          onRetry={isNotFound(work.error) ? undefined : () => void work.refetch()}
          retrying={work.isFetching}
          action={
            <Button asChild>
              <Link to="/work">Back to work</Link>
            </Button>
          }
        />
      </div>
    );
  }
  const send = (c: WorkChange, then: () => void) =>
    change.mutate(c, { onSuccess: then, onError: (e) => toast({ title: "That didn't work", description: friendlyMessage(e), tone: "danger" }) });
  const closed = w?.status === "done" || w?.status === "cancelled";
  const newCost = Number(cost);
  return (
    <Page>
      <PageHeader
        crumbs={[{ label: "Work", to: "/work" }, { label: shortId(workId) }]}
        title={w?.title ?? "Work"}
        meta={w ? <WorkStatusBadge status={w.status} /> : null}
        actions={
          w && canChange && !closed ? (
            <>
              <Button onClick={() => setCancelling(true)} data-testid="work-cancel">
                Cancel work
              </Button>
              {!w.steps.some((s) => s.status === "running") && (
                <Button variant="primary" loading={change.isPending} onClick={() => send({ close: "done" }, () => toast({ title: "Marked as done", tone: "success" }))} data-testid="work-done">
                  Mark as done
                </Button>
              )}
            </>
          ) : null
        }
      />
      <PageBody wide>
        {!w ? (
          <Skeleton className="h-96" />
        ) : (
          <>
            {work.isError && <ErrorBanner error={work.error} what="this work" onRetry={() => void work.refetch()} />}
            {w.reason && (
              <div role="status" className="flex flex-wrap items-center gap-3 rounded-sm border border-warning/30 bg-warning-subtle px-3 py-2.5 text-[13px] text-warning" data-testid="work-reason">
                <span>{w.reason}</span>
                {(w.approvals ?? []).length > 0 && (
                  <Link to="/approvals" className="font-medium underline">
                    Go to approvals
                  </Link>
                )}
              </div>
            )}
            <div className="grid gap-6 lg:grid-cols-[1fr_360px]">
              <div className="flex min-w-0 flex-col gap-6">
                {w.summary && (
                  <Card>
                    <CardHeader title="Result" description="What the lead agent said last." />
                    <CardBody className="whitespace-pre-wrap break-words text-[13px] text-fg-secondary">{w.summary}</CardBody>
                  </Card>
                )}
                <Card>
                  <CardHeader title="Tasks" description="What the lead agent gave to other agents." />
                  {w.tasks.length === 0 ? (
                    <CardBody className="text-[13px] text-fg-muted">It has started no tasks.</CardBody>
                  ) : (
                    <div>
                      {w.tasks.map((t) => (
                        <Task key={t.id} task={t} work={w} names={names} />
                      ))}
                    </div>
                  )}
                </Card>
                <Card>
                  <CardHeader title="Messages to the lead agent" />
                  <CardBody className="flex flex-col gap-4">
                    {w.messages.map((m) => (
                      <div key={m.id} className="flex flex-col gap-1" data-testid="work-message">
                        <span className="text-xs text-fg-muted">
                          {m.event ? "An event" : m.by || "Someone"}, {relativeTime(m.at)}
                        </span>
                        <p className="max-h-80 overflow-auto whitespace-pre-wrap break-words text-[13px] text-fg-secondary">{m.text}</p>
                      </div>
                    ))}
                    {canChange && w.status !== "cancelled" && (
                      <form
                        className="flex flex-col items-start gap-2"
                        onSubmit={(e) => {
                          e.preventDefault();
                          if (text.trim() && !change.isPending) send({ message: text }, () => setText(""));
                        }}
                      >
                        <Textarea
                          aria-label="Message to the lead agent"
                          rows={3}
                          value={text}
                          onChange={(e) => setText(e.target.value)}
                          placeholder={w.status === "working" ? "It gets this in its next turn" : "It starts again with this"}
                        />
                        <Button type="submit" size="sm" variant="primary" disabled={!text.trim()} loading={change.isPending} data-testid="work-send">
                          Send
                        </Button>
                      </form>
                    )}
                  </CardBody>
                </Card>
              </div>
              <div className="flex min-w-0 flex-col gap-6">
                <Card>
                  <CardHeader title="Details" />
                  <CardBody>
                    <KeyValue
                      items={[
                        ["Lead agent", <AgentLink id={w.agentId} names={names} />],
                        ["Version", w.environment ? <EnvBadge env={w.environment} /> : "Latest"],
                        ...(w.about ? [["About", <WebLink url={w.about} />] as [string, React.ReactNode]] : []),
                        ["Cost so far", usd(w.costUsd)],
                        [
                          "Cost limit",
                          <span className="flex items-center gap-2">
                            {w.limits.maxCostUsd ? usd(w.limits.maxCostUsd) : "None"}
                            {canChange && !closed && (
                              <Button size="sm" variant="ghost" onClick={() => setCost(String(w.limits.maxCostUsd || ""))} data-testid="work-limit">
                                Change
                              </Button>
                            )}
                          </span>,
                        ],
                        ...(w.accountId ? [["Account", <AccountLink id={w.accountId} />] as [string, React.ReactNode]] : []),
                        ["Started", dateTime(w.createdAt)],
                      ]}
                    />
                  </CardBody>
                </Card>
                {w.pullRequests.length > 0 && (
                  <Card>
                    <CardHeader title="Pull requests" />
                    <CardBody className="flex flex-col gap-2 text-[13px]" data-testid="work-pull-requests">
                      {w.pullRequests.map((p) => (
                        <span key={p.url} className="flex min-w-0 items-center gap-2">
                          <GitPullRequest className="size-3.5 shrink-0 text-fg-muted" />
                          <WebLink url={p.url}>{p.title || undefined}</WebLink>
                          {p.gaveUp ? (
                            <Badge tone="danger">Checks fail</Badge>
                          ) : (
                            p.state !== "open" && <Badge tone={p.state === "merged" ? "success" : "neutral"}>{p.state === "merged" ? "Merged" : "Closed"}</Badge>
                          )}
                        </span>
                      ))}
                    </CardBody>
                  </Card>
                )}
                <Card>
                  <CardHeader
                    title="Turns of the lead agent"
                    actions={
                      w.threadId ? (
                        <Link to="/threads/$threadId" params={{ threadId: w.threadId }} className="text-xs text-accent-text hover:underline">
                          Open the conversation
                        </Link>
                      ) : undefined
                    }
                  />
                  <CardBody>
                    <Steps steps={w.steps.filter((s) => !s.taskId)} />
                  </CardBody>
                </Card>
              </div>
            </div>
          </>
        )}
      </PageBody>
      <Dialog open={cancelling} onOpenChange={(o) => !o && !change.isPending && setCancelling(false)}>
        <DialogContent
          size="sm"
          title="Cancel this work?"
          description="Its runs stop, and it can't be started again. Branches and pull requests stay as they are."
          footer={
            <>
              <Button onClick={() => setCancelling(false)} disabled={change.isPending}>
                Keep it
              </Button>
              <Button variant="danger" loading={change.isPending} onClick={() => send({ close: "cancel" }, () => setCancelling(false))} data-testid="work-cancel-confirm">
                Cancel work
              </Button>
            </>
          }
        />
      </Dialog>
      <Dialog open={cost !== null} onOpenChange={(o) => !o && !change.isPending && setCost(null)}>
        <DialogContent
          size="sm"
          title="Change the cost limit"
          description="Once the ended runs have cost this much, no other run starts."
          footer={
            <>
              <Button onClick={() => setCost(null)} disabled={change.isPending}>
                Cancel
              </Button>
              <Button variant="primary" disabled={!(newCost >= 0)} loading={change.isPending} onClick={() => send({ limits: { maxCostUsd: newCost } }, () => setCost(null))}>
                Save
              </Button>
            </>
          }
        >
          <Field label="Cost limit in USD" htmlFor="work-new-cost" hint="Empty means none.">
            <Input id="work-new-cost" type="number" min={0} step="any" value={cost ?? ""} onChange={(e) => setCost(e.target.value)} />
          </Field>
        </DialogContent>
      </Dialog>
    </Page>
  );
};
