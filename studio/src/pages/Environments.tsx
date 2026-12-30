import React from "react";
import { Link } from "@tanstack/react-router";
import { ArrowRight, GitBranch } from "lucide-react";
import { activeSpecOf, useAgents } from "../api/hooks";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { Badge, Button, Card, EmptyState, EnvBadge, Skeleton } from "../ui";
import { relativeTime } from "../lib/format";
import { ErrorState, RefreshError } from "../components/app/ErrorState";
import { unavailableHelpers } from "../components/app/helpers";

export const EnvironmentsPage: React.FC = () => {
  const agents = useAgents();
  const withArchived = useAgents(true);
  const list = agents.data ?? [];
  return (
    <Page>
      <PageHeader title="Environments" description="What's running in dev and prod for every agent. Promote from an agent's Deploy tab." />
      <PageBody>
        <RefreshError q={agents} what="environments" />
        <Card>
          {agents.isPending ? (
            <Skeleton className="m-4 h-32" />
          ) : agents.isError && !agents.data ? (
            <ErrorState error={agents.error} what="environments" onRetry={() => void agents.refetch()} retrying={agents.isFetching} />
          ) : list.length === 0 ? (
            <EmptyState icon={<GitBranch />} title="No agents yet" />
          ) : (
            <table className="w-full text-[13px]" data-testid="environments-table">
              <thead className="border-b border-line-subtle text-left text-xs text-fg-muted">
                <tr>
                  <th className="px-4 py-2 font-medium">Agent</th>
                  <th className="px-4 py-2 font-medium">Latest</th>
                  <th className="px-4 py-2 font-medium">dev</th>
                  <th className="px-4 py-2 font-medium" />
                  <th className="px-4 py-2 font-medium">prod</th>
                  <th className="px-4 py-2 font-medium">Last deploy</th>
                  <th className="px-4 py-2" />
                </tr>
              </thead>
              <tbody className="divide-y divide-line-subtle">
                {list.map((a) => {
                  const dev = a.environments?.dev;
                  const prod = a.environments?.prod;
                  const last = a.deployments?.[a.deployments.length - 1];
                  const pending = dev && dev !== prod;
                  const missing = prod ? unavailableHelpers(a.versions[String(prod)], withArchived.data) : [];
                  return (
                    <tr key={a.id}>
                      <td className="px-4 py-2.5 font-medium text-fg">{activeSpecOf(a)?.metadata?.name || a.id}</td>
                      <td className="px-4 py-2.5 font-mono text-xs">v{a.latestVersion}</td>
                      <td className="px-4 py-2.5">
                        <EnvBadge env="dev" empty={!dev}>
                          {dev ? `v${dev}` : "—"}
                        </EnvBadge>
                      </td>
                      <td className="px-1 text-fg-disabled">
                        <ArrowRight className="size-4" />
                      </td>
                      <td className="px-4 py-2.5">
                        <span className="flex items-center gap-2">
                          <EnvBadge env="prod" empty={!prod}>
                            {prod ? `v${prod}` : "—"}
                          </EnvBadge>
                          {pending && <Badge tone="info">Pending promotion</Badge>}
                          {missing.length > 0 && (
                            <Badge tone="warning" title={`Not in prod or archived: ${missing.map((h) => h.name).join(", ")}`} data-testid={`helpers-missing-${a.id}`}>
                              {missing.length === 1 ? "1 helper unavailable" : `${missing.length} helpers unavailable`}
                            </Badge>
                          )}
                        </span>
                      </td>
                      <td className="px-4 py-2.5 text-xs text-fg-muted">
                        {last ? `${last.environment} · ${relativeTime(last.at)}${last.actor ? ` · ${last.actor}` : ""}` : "—"}
                      </td>
                      <td className="px-4 py-2.5 text-right">
                        <Button asChild size="sm" variant="ghost">
                          <Link to="/agents/$agentId/deploy" params={{ agentId: a.id }}>
                            Deploy <ArrowRight />
                          </Link>
                        </Button>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          )}
        </Card>
      </PageBody>
    </Page>
  );
};
