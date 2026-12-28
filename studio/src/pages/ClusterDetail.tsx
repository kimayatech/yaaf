import React, { useMemo, useState } from "react";
import { Link, useNavigate, useParams } from "@tanstack/react-router";
import { Activity, KeyRound, PauseCircle, PlayCircle, Server, Trash2 } from "lucide-react";
import {
  useClusterDeployment,
  useClusters,
  useDeleteCluster,
  useDrainCluster,
  useRotateClusterToken,
  useRuns,
  useUsageSummary,
} from "../api/hooks";
import { useCan, useIsOperator } from "../auth";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import {
  Badge,
  Button,
  Card,
  CardBody,
  CardHeader,
  CopyButton,
  Dialog,
  DialogContent,
  EmptyState,
  HarnessBadge,
  KeyValue,
  Skeleton,
  StatTile,
  useToast,
} from "../ui";
import { compactNum, dateTime, duration, num, relativeTime, usd } from "../lib/format";
import { AgentLink, RunStatusBadge, clusterModeLabel, clusterStatusTone, useAgentNames } from "../components/app/common";
import { ErrorState, InlineError, RefreshError } from "../components/app/ErrorState";
import { usesStudioKeys } from "../components/app/ProviderSetup";
import { friendlyMessage } from "../lib/errors";

/** Recent runs fetched to find this cluster's activity; the runs API has no cluster filter yet. */
const RECENT_RUNS = 100;

export const ClusterDetailPage: React.FC = () => {
  const { clusterId } = useParams({ from: "/shell/fleet/$clusterId" });
  const can = useCan();
  const isAdmin = can("admin");
  const isOperator = useIsOperator();
  const toast = useToast();
  const clusters = useClusters();
  const usage = useUsageSummary();
  const runs = useRuns({ limit: RECENT_RUNS });
  const names = useAgentNames();
  const navigate = useNavigate();

  const drain = useDrainCluster();
  const rotateToken = useRotateClusterToken();
  const delCluster = useDeleteCluster();

  const [rotatedToken, setRotatedToken] = useState<string | null>(null);
  const [confirmDelete, setConfirmDelete] = useState(false);

  const c = clusters.data?.find((x) => x.id === clusterId);
  const deployment = useClusterDeployment(c?.deploymentId ?? null);
  const stats = usage.data?.byCluster?.[clusterId];
  const clusterRuns = useMemo(() => (runs.data?.items ?? []).filter((r) => r.clusterId === clusterId), [runs.data, clusterId]);

  if (!clusters.data && clusters.isError) {
    return (
      <div className="flex h-full items-center justify-center">
        <ErrorState error={clusters.error} what="clusters" onRetry={() => void clusters.refetch()} retrying={clusters.isFetching} />
      </div>
    );
  }
  if (clusters.data && !c) {
    return (
      <div className="flex h-full items-center justify-center">
        <EmptyState
          icon={<Server />}
          title="Cluster not found"
          description="It may have been removed, or it hasn't connected to this control plane yet."
          action={
            <Button asChild>
              <Link to="/fleet">Back to fleet</Link>
            </Button>
          }
        />
      </div>
    );
  }

  return (
    <Page>
      <PageHeader
        crumbs={[{ label: "Fleet", to: "/fleet" }, { label: c?.name ?? clusterId }]}
        title={c?.name ?? clusterId}
        meta={
          c ? (
            <Badge tone={clusterStatusTone(c.status)} dot data-testid="cluster-status-badge">
              {c.status}
            </Badge>
          ) : null
        }
        description={c ? `${clusterModeLabel(c.mode)} agent plane in ${c.region}` : undefined}
        actions={
          c && isAdmin && (isOperator || c.id !== "local") ? (
            <div className="flex flex-wrap items-center gap-2">
              <Button
                size="sm"
                variant="secondary"
                loading={drain.isPending}
                data-testid="drain-cluster-btn"
                onClick={() =>
                  drain.mutate(
                    { id: c.id, draining: !c.draining },
                    {
                      onSuccess: (updated) =>
                        toast({
                          title: updated.draining ? `Draining ${c.name}` : `Resumed ${c.name}`,
                          description: updated.draining ? "yaaf won't send new runs to this cluster." : "Cluster is accepting runs again.",
                          tone: "success",
                        }),
                      onError: (e) => toast({ title: "Couldn't update drain state", description: friendlyMessage(e), tone: "danger" }),
                    },
                  )
                }
              >
                {c.draining ? <PlayCircle /> : <PauseCircle />}
                {c.draining ? "Resume traffic" : "Drain"}
              </Button>
              {c.mode === "byoc" && (
                <Button
                  size="sm"
                  variant="secondary"
                  loading={rotateToken.isPending}
                  data-testid="rotate-token-btn"
                  onClick={() =>
                    rotateToken.mutate(c.id, {
                      onSuccess: (res) => setRotatedToken(res.joinToken),
                      onError: (e) => toast({ title: "Couldn't rotate token", description: friendlyMessage(e), tone: "danger" }),
                    })
                  }
                >
                  <KeyRound /> Rotate token
                </Button>
              )}
              {c.id !== "local" && (
                <Button size="sm" variant="danger" onClick={() => setConfirmDelete(true)} data-testid="delete-cluster-btn">
                  <Trash2 /> Remove
                </Button>
              )}
            </div>
          ) : undefined
        }
      />
      <PageBody>
        <RefreshError q={clusters} what="this cluster" />
        {!c ? (
          <Skeleton className="h-64" />
        ) : (
          <>
            <div className="grid grid-cols-2 gap-4 lg:grid-cols-4">
              <StatTile label="Runs" value={stats ? num(stats.runs) : "—"} hint="All time on this cluster" />
              <StatTile label="Tokens" value={stats ? compactNum(stats.inputTokens + stats.outputTokens) : "—"} />
              <StatTile label="Estimated cost" value={stats ? usd(stats.estimatedCostUsd) : "—"} />
              <StatTile label="Last heartbeat" value={relativeTime(c.lastSeenAt)} hint={dateTime(c.lastSeenAt)} />
            </div>
            <InlineError q={usage} what="usage for this cluster" />
            <div className="grid gap-6 lg:grid-cols-[1fr_340px]">
              <div className="flex min-w-0 flex-col gap-6">
                <Card className="min-w-0">
                  <CardHeader title="Recent runs" description={`Runs on this cluster among the last ${RECENT_RUNS} in the workspace.`} />
                  {runs.isPending ? (
                    <Skeleton className="m-4 h-32" />
                  ) : runs.isError && !runs.data ? (
                    <InlineError q={runs} what="runs" className="p-4" />
                  ) : clusterRuns.length === 0 ? (
                    <EmptyState icon={<Activity />} title="No recent runs here" description="Runs on this cluster appear here." />
                  ) : (
                    <ul className="divide-y divide-line-subtle" data-testid="cluster-runs">
                      {clusterRuns.map((r) => (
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

                {deployment.data && (
                  <Card className="min-w-0">
                    <CardHeader
                      title="Provisioning logs"
                      description={`${deployment.data.id} · ${deployment.data.target} (${deployment.data.mode})`}
                      actions={
                        <Badge tone={deployment.data.status === "succeeded" ? "success" : deployment.data.status === "failed" ? "danger" : "info"} dot>
                          {deployment.data.status}
                        </Badge>
                      }
                    />
                    <CardBody>
                      <pre className="max-h-64 overflow-auto rounded-sm border border-line bg-canvas p-3 font-mono text-xs leading-relaxed text-fg-secondary">
                        {deployment.data.logs.join("\n")}
                      </pre>
                    </CardBody>
                  </Card>
                )}
              </div>

              <Card className="h-fit">
                <CardHeader title="Details" />
                <CardBody className="flex flex-col gap-4">
                  <KeyValue
                    items={[
                      [
                        "Cluster ID",
                        <span className="flex items-center gap-1.5 font-mono text-xs">
                          {c.id} <CopyButton value={c.id} label="Copy cluster ID" />
                        </span>,
                      ],
                      ["Mode", clusterModeLabel(c.mode)],
                      ["Region", c.region],
                      ...(c.version || c.upgradeTo
                        ? [
                            [
                              "yaaf version",
                              <span className="flex flex-wrap items-center gap-1.5" data-testid="cluster-version">
                                <span className="font-mono text-xs">{c.version ?? "Not reported"}</span>
                                {c.upgradeTo && <Badge tone="warning">Upgrade to {c.upgradeTo}</Badge>}
                              </span>,
                            ] as [string, React.ReactNode],
                          ]
                        : []),
                      ["Driver", <span className="font-mono text-xs">{c.driver}</span>],
                      ...(c.namespace ? [["Namespace", <span className="font-mono text-xs">{c.namespace}</span>] as [string, React.ReactNode]] : []),
                      ...(c.engine ? [["Engine", <span className="break-all font-mono text-xs">{c.engine}</span>] as [string, React.ReactNode]] : []),
                      ...(c.endpoint ? [["Endpoint", <span className="truncate font-mono text-xs">{c.endpoint}</span>] as [string, React.ReactNode]] : []),
                      [
                        "Model keys",
                        usesStudioKeys(c)
                          ? "Uses the keys saved in Studio"
                          : c.providers
                            ? c.providers.join(", ") || "None set on this cluster"
                            : "Not reported",
                      ],
                      ["Connected", dateTime(c.connectedAt)],
                    ]}
                  />
                  {c.upgradeTo && isAdmin && (
                    <div className="flex flex-col gap-1.5">
                      <span className="text-xs font-medium text-fg-secondary">Upgrade a Helm install</span>
                      <span className="flex items-center gap-1.5 rounded-sm border border-line bg-canvas px-2.5 py-1.5">
                        <code className="min-w-0 flex-1 truncate font-mono text-xs text-fg-secondary">yaaf cluster upgrade {c.id}</code>
                        <CopyButton value={`yaaf cluster upgrade ${c.id}`} label="Copy upgrade command" />
                      </span>
                    </div>
                  )}
                  <div className="flex flex-col gap-1.5">
                    <span className="text-xs font-medium text-fg-secondary">Harnesses</span>
                    <div className="flex flex-wrap gap-1.5">
                      {c.harnesses.map((h) => (
                        <HarnessBadge key={h} harness={h} />
                      ))}
                    </div>
                  </div>
                </CardBody>
              </Card>
            </div>
          </>
        )}

        <Dialog open={!!rotatedToken} onOpenChange={(o) => !o && setRotatedToken(null)}>
          <DialogContent
            title="New cluster join token"
            description="Copy this token now. It replaces the previous one and won't be shown again."
            footer={<Button variant="primary" onClick={() => setRotatedToken(null)}>Done</Button>}
          >
            {rotatedToken && (
              <div className="flex items-center gap-2 rounded-sm border border-line bg-subtle p-2.5">
                <code className="min-w-0 flex-1 truncate font-mono text-xs text-fg">{rotatedToken}</code>
                <CopyButton value={rotatedToken} label="Copy join token" />
              </div>
            )}
          </DialogContent>
        </Dialog>

        <Dialog open={confirmDelete} onOpenChange={setConfirmDelete}>
          <DialogContent
            title={`Remove cluster ${c?.name ?? clusterId}?`}
            description={`${
              c?.ownsEngine
                ? "This deletes its engine from Vertex AI Agent Engine."
                : c?.engine
                  ? "This disconnects the engine from yaaf. The engine itself stays in your Google Cloud project."
                  : "This disconnects the cluster from Fleet and revokes its join token."
            } Agents set to run on it will need another cluster.`}
            footer={
              <>
                <Button onClick={() => setConfirmDelete(false)}>Cancel</Button>
                <Button
                  variant="danger"
                  loading={delCluster.isPending}
                  data-testid="confirm-delete-cluster-btn"
                  onClick={() => {
                    if (!c) return;
                    delCluster.mutate(c.id, {
                      onSuccess: () => {
                        toast({ title: `Removed cluster ${c.name}`, tone: "success" });
                        setConfirmDelete(false);
                        void navigate({ to: "/fleet" });
                      },
                      onError: (e) => toast({ title: "Couldn't remove cluster", description: friendlyMessage(e), tone: "danger" }),
                    });
                  }}
                >
                  Remove cluster
                </Button>
              </>
            }
          >
            <p className="text-[13px] text-fg-secondary">This can't be undone.</p>
          </DialogContent>
        </Dialog>
      </PageBody>
    </Page>
  );
};
