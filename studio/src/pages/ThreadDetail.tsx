import React from "react";
import { Link, useParams } from "@tanstack/react-router";
import { MarkdownRenderer } from "@yaaf-ai/react";
import { MessagesSquare } from "lucide-react";
import { useThread, useThreadEvents } from "../api/hooks";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { Badge, Button, Card, CardBody, CardHeader, CopyButton, EmptyState, HarnessBadge, KeyValue, Skeleton, Tabs, TabsContent, TabsList, TabsTrigger, cn } from "../ui";
import { dateTime, shortId } from "../lib/format";
import { AccountLink } from "../components/app/accounts";
import { AgentLink, useAgentNames } from "../components/app/common";
import { RunsTable } from "../components/app/tables";
import { TraceList } from "../components/app/Trace";
import { ErrorBanner, ErrorState } from "../components/app/ErrorState";
import { isNotFound } from "../lib/errors";

export const ThreadDetailPage: React.FC = () => {
  const { threadId } = useParams({ from: "/shell/threads/$threadId" });
  const thread = useThread(threadId);
  const events = useThreadEvents(threadId);
  const names = useAgentNames();

  const t = thread.data;
  // Keep showing loaded data when a background refresh fails; "not found" only when the API says 404.
  if (!t && thread.isError) {
    return (
      <div className="flex h-full items-center justify-center">
        <ErrorState
          error={thread.error}
          what="this thread"
          onRetry={isNotFound(thread.error) ? undefined : () => void thread.refetch()}
          retrying={thread.isFetching}
          action={
            isNotFound(thread.error) ? (
              <Button asChild>
                <Link to="/threads">Back to threads</Link>
              </Button>
            ) : undefined
          }
        />
      </div>
    );
  }
  const messages = (t?.messages ?? []).filter((m) => m.role === "user" || m.role === "assistant");
  let prevHarness: string | undefined;

  return (
    <Page>
      <PageHeader
        crumbs={[{ label: "Threads", to: "/threads" }, { label: shortId(threadId) }]}
        title={t ? `Thread with ${t.endUserId}` : "Thread"}
        meta={t?.lastHarness ? <HarnessBadge harness={t.lastHarness} /> : null}
        description={t ? <>Agent: <AgentLink id={t.agentId} names={names} /></> : undefined}
      />
      <PageBody wide>
        {!t ? (
          <Skeleton className="h-96" />
        ) : (
          <>
          {thread.isError && <ErrorBanner error={thread.error} what="this thread" onRetry={() => void thread.refetch()} />}
          <div className="grid gap-6 lg:grid-cols-[1fr_360px]">
            <Tabs defaultValue="transcript" className="min-w-0">
              <TabsList>
                <TabsTrigger value="transcript">Transcript</TabsTrigger>
                <TabsTrigger value="runs">Runs</TabsTrigger>
                <TabsTrigger value="events">Events</TabsTrigger>
              </TabsList>
              <TabsContent value="transcript">
                <Card>
                  {messages.length === 0 ? (
                    <EmptyState icon={<MessagesSquare />} title="No messages yet" />
                  ) : (
                    <ol className="flex flex-col gap-4 p-5" data-testid="thread-transcript">
                      {messages.map((m, i) => {
                        const switched = m.role === "assistant" && m.harness && prevHarness && m.harness !== prevHarness;
                        if (m.role === "assistant" && m.harness) prevHarness = m.harness;
                        return (
                          <li key={i} className="flex flex-col gap-1.5">
                            {switched && (
                              <div className="my-1 flex items-center gap-2 text-[11px] text-fg-muted">
                                <span className="h-px flex-1 bg-line-subtle" /> Handoff to {m.harness} <span className="h-px flex-1 bg-line-subtle" />
                              </div>
                            )}
                            <div className={cn("flex items-center gap-2 text-xs", m.role === "user" ? "text-fg-secondary" : "text-fg")}>
                              <span className="font-medium">{m.role === "user" ? t.endUserId : names[t.agentId] ?? "Agent"}</span>
                              {m.role === "assistant" && m.harness && <HarnessBadge harness={m.harness} />}
                              {m.model && <span className="font-mono text-[11px] text-fg-muted">{m.model}</span>}
                            </div>
                            <div
                              className={cn(
                                "rounded-md px-3.5 py-2.5 text-[13px] leading-relaxed",
                                m.role === "user" ? "self-start bg-subtle text-fg" : "border border-line-subtle bg-surface text-fg",
                              )}
                            >
                              <MarkdownRenderer text={m.content} />
                            </div>
                          </li>
                        );
                      })}
                    </ol>
                  )}
                </Card>
              </TabsContent>
              <TabsContent value="runs">
                <RunsTable filter={{ threadId }} hideAgent />
              </TabsContent>
              <TabsContent value="events">
                <Card className="h-[60vh]">
                  <TraceList events={events.data ?? []} compact className="h-full" />
                </Card>
              </TabsContent>
            </Tabs>
            <Card className="h-fit">
              <CardHeader title="Details" />
              <CardBody>
                <KeyValue
                  items={[
                    [
                      "Thread ID",
                      <span className="flex items-center gap-1.5 font-mono text-xs">
                        {shortId(t.id)} <CopyButton value={t.id} label="Copy thread ID" />
                      </span>,
                    ],
                    ["Agent", <AgentLink id={t.agentId} names={names} />],
                    ["End user", <span className="font-mono text-xs">{t.endUserId}</span>],
                    ...(t.accountId ? [["Account", <AccountLink id={t.accountId} />] as [string, React.ReactNode]] : []),
                    ["Channel", <Badge tone="outline">{t.channel ?? "web"}</Badge>],
                    ["Last harness", t.lastHarness ? <HarnessBadge harness={t.lastHarness} /> : "—"],
                    ["Last model", <span className="font-mono text-xs">{t.lastModel || "—"}</span>],
                    ["Started", dateTime(t.createdAt)],
                    ["Last activity", dateTime(t.updatedAt)],
                  ]}
                />
              </CardBody>
            </Card>
          </div>
          </>
        )}
      </PageBody>
    </Page>
  );
};
