import React from "react";
import { Link, useNavigate } from "@tanstack/react-router";
import { Activity, ArrowRight, Bot, Coins, Cpu, Plus, Server, Zap } from "lucide-react";
import { activeSpecOf, useAgents, useClusters, useRuns, useUsageSummary } from "../api/hooks";
import { useCan, useCurrentUser } from "../auth";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { useNewAgent } from "../shell/NewAgentDialog";
import { Badge, Button, Card, CardHeader, EmptyState, HarnessBadge, Skeleton, StatTile } from "../ui";
import { compactNum, duration, num, relativeTime, usd } from "../lib/format";
import { AgentLink, EnvBadges, RunStatusBadge, useAgentNames } from "../components/app/common";
import { InlineError } from "../components/app/ErrorState";
import { SetupChecklist } from "../components/app/SetupChecklist";
import { useHarnessOptions } from "../components/app/ProviderSetup";

export const HomePage: React.FC = () => {
  const me = useCurrentUser();
  const can = useCan();
  const newAgent = useNewAgent();
  const navigate = useNavigate();
  const agents = useAgents();
  const runs = useRuns({ limit: 8 });
  const usage = useUsageSummary();
  const clusters = useClusters();
  const names = useAgentNames();
  const harnessOpts = useHarnessOptions();

  const first = (me.name || "").split(" ")[0];
  const online = clusters.data?.filter((c) => c.status === "online").length ?? 0;
  const recentAgents = [...(agents.data ?? [])].sort((a, b) => b.updatedAt.localeCompare(a.updatedAt)).slice(0, 5);

  return (
    <Page>
      <PageHeader
        title={first && first !== "Local" ? `Welcome back, ${first}` : "Home"}
        description={`Overview of ${me.workspace.name}: agents, recent activity and spend.`}
        actions={
          can("developer") ? (
            <Button variant="primary" onClick={newAgent} data-testid="home-new-agent">
              <Plus /> New agent
            </Button>
          ) : null
        }
      />
      <PageBody>
        <SetupChecklist />
        <div className="grid grid-cols-2 gap-4 lg:grid-cols-4">
          <StatTile label="Agents" icon={<Bot />} value={agents.data ? num(agents.data.length) : "—"} hint="Active, not archived" data-testid="stat-agents" />
          <StatTile label="Runs" icon={<Activity />} value={usage.data ? num(usage.data.totalRuns) : "—"} hint="All time" />
          <StatTile
            label="Tokens"
            icon={<Zap />}
            value={usage.data ? compactNum(usage.data.totalInputTokens + usage.data.totalOutputTokens) : "—"}
            hint={usage.data ? `${compactNum(usage.data.totalInputTokens)} in · ${compactNum(usage.data.totalOutputTokens)} out` : undefined}
          />
          <StatTile label="Estimated cost" icon={<Coins />} value={usage.data ? usd(usage.data.totalCostUsd) : "—"} hint="List-price estimate" />
        </div>
        <InlineError q={usage} what="usage totals" />

        <div className="grid gap-6 lg:grid-cols-3">
          <Card className="lg:col-span-2">
            <CardHeader
              title="Recent runs"
              actions={
                <Button asChild variant="ghost" size="sm">
                  <Link to="/runs">
                    View all <ArrowRight />
                  </Link>
                </Button>
              }
            />
            {runs.isError && !runs.data ? (
              <InlineError q={runs} what="recent runs" className="p-4" />
            ) : runs.isPending ? (
              <div className="flex flex-col gap-2 p-4">
                {Array.from({ length: 4 }).map((_, i) => (
                  <Skeleton key={i} className="h-9" />
                ))}
              </div>
            ) : (runs.data?.items.length ?? 0) === 0 ? (
              <EmptyState
                icon={<Activity />}
                title="No runs yet"
                description="Runs appear here when anyone chats with an agent, from Studio, your app or a channel."
              />
            ) : (
              <ul className="divide-y divide-line-subtle" data-testid="home-recent-runs">
                {runs.data!.items.map((r) => (
                  <li key={r.id}>
                    <button
                      type="button"
                      onClick={() => void navigate({ to: "/runs/$runId", params: { runId: r.id } })}
                      className="flex w-full cursor-pointer items-center gap-3 px-4 py-2.5 text-left text-[13px] hover:bg-subtle"
                    >
                      <RunStatusBadge status={r.status} />
                      <span className="min-w-0 flex-1 truncate">
                        <AgentLink id={r.agentId} names={names} />
                        <span className="ml-2 text-fg-muted">{r.prompt || "—"}</span>
                      </span>
                      <HarnessBadge harness={r.harness} className="hidden md:inline-flex" />
                      <span className="w-16 text-right font-mono text-xs text-fg-muted">{duration(r.durationMs)}</span>
                      <span className="w-24 text-right text-xs text-fg-muted">{relativeTime(r.createdAt)}</span>
                    </button>
                  </li>
                ))}
              </ul>
            )}
          </Card>

          <div className="flex flex-col gap-6">
            <Card>
              <CardHeader
                title="Agents"
                actions={
                  <Button asChild variant="ghost" size="sm">
                    <Link to="/agents">
                      All agents <ArrowRight />
                    </Link>
                  </Button>
                }
              />
              {agents.isError && !agents.data ? (
                <InlineError q={agents} what="agents" className="p-4" />
              ) : agents.isPending ? (
                <div className="p-4">
                  <Skeleton className="h-24" />
                </div>
              ) : recentAgents.length === 0 ? (
                <EmptyState
                  icon={<Bot />}
                  title="Create your first agent"
                  description="Start from a template, test it in the playground, then deploy to dev and prod."
                  action={
                    can("developer") ? (
                      <Button variant="primary" onClick={newAgent}>
                        <Plus /> New agent
                      </Button>
                    ) : undefined
                  }
                />
              ) : (
                <ul className="divide-y divide-line-subtle">
                  {recentAgents.map((a) => {
                    const spec = activeSpecOf(a);
                    return (
                      <li key={a.id} className="flex flex-col gap-1 px-4 py-2.5">
                        <div className="flex items-center justify-between gap-2">
                          <AgentLink id={a.id} names={names} className="text-[13px]" />
                          <span className="font-mono text-[11px] text-fg-muted">v{a.latestVersion}</span>
                        </div>
                        <div className="flex items-center gap-2">
                          {spec?.runtime?.harness && <HarnessBadge harness={spec.runtime.harness} />}
                          <EnvBadges agent={a} />
                        </div>
                      </li>
                    );
                  })}
                </ul>
              )}
            </Card>

            <Card>
              <CardHeader
                title="Runtime"
                actions={
                  <Button asChild variant="ghost" size="sm">
                    <Link to="/fleet">
                      Fleet <ArrowRight />
                    </Link>
                  </Button>
                }
              />
              <div className="flex flex-col gap-2 px-4 pb-4 text-[13px]">
                <InlineError q={clusters} what="clusters" />
                <div className="flex items-center justify-between">
                  <span className="flex items-center gap-2 text-fg-secondary">
                    <Server className="size-4 text-fg-muted" /> Clusters online
                  </span>
                  <Badge tone={online > 0 ? "success" : "warning"} dot>
                    {online} / {clusters.data?.length ?? 0}
                  </Badge>
                </div>
                <div className="flex items-center justify-between">
                  <span className="flex items-center gap-2 text-fg-secondary">
                    <Cpu className="size-4 text-fg-muted" /> Harnesses ready
                  </span>
                  <span className="font-mono text-xs text-fg-muted" data-testid="home-harnesses-ready">
                    {harnessOpts.loaded
                      ? `${harnessOpts.harnesses.filter((h) => harnessOpts.ready(h)).length} / ${harnessOpts.harnesses.length}`
                      : "—"}
                  </span>
                </div>
              </div>
            </Card>
          </div>
        </div>
      </PageBody>
    </Page>
  );
};
