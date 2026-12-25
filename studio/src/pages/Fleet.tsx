import React, { useState } from "react";
import { Link, useNavigate, useSearch } from "@tanstack/react-router";
import type { ClusterTarget, DeployClusterResult, DeploymentJob } from "@yaaf-ai/react";
import { ArrowRight, CheckCircle2, Cloud, Plus, Rocket, Server, Terminal } from "lucide-react";
import { useClusterDeployment, useClusterDeployments, useClusters, useDeployCluster, useHealth } from "../api/hooks";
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
  Field,
  HarnessBadge,
  Input,
  KeyValue,
  Segmented,
  Select,
  Skeleton,
  StatTile,
  SwitchRow,
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
  Textarea,
  useToast,
} from "../ui";
import { relativeTime } from "../lib/format";
import { RoleGate, SectionTitle, clusterModeLabel, clusterStatusTone } from "../components/app/common";
import { ErrorState, RefreshError } from "../components/app/ErrorState";
import { useCan, useIsOperator } from "../auth";
import { VertexSetupSteps } from "../components/app/VertexSetupSteps";
import { friendlyMessage } from "../lib/errors";

const TARGET_META: Record<ClusterTarget, { label: string; kind: "k8s" | "docker" | "cloud"; defaultRegion: string }> = {
  "gke-gvisor": { label: "GKE + gVisor (recommended)", kind: "k8s", defaultRegion: "us-central1" },
  kubernetes: { label: "Kubernetes (Helm)", kind: "k8s", defaultRegion: "us-east-1" },
  docker: { label: "Docker / BYOC Host", kind: "docker", defaultRegion: "local" },
  "bedrock-agentcore": { label: "AWS Bedrock AgentCore", kind: "cloud", defaultRegion: "us-east-1" },
  "vertex-agent-engine": { label: "GCP Vertex AI Agent Engine", kind: "cloud", defaultRegion: "us-central1" },
  "azure-foundry": { label: "Azure AI Foundry", kind: "cloud", defaultRegion: "eastus" },
};

export const FleetPage: React.FC = () => {
  const clusters = useClusters();
  const deployments = useClusterDeployments();
  const health = useHealth();
  const search = useSearch({ strict: false }) as { deploy?: boolean };
  const navigate = useNavigate();
  const isAdmin = useCan()("admin");
  const [deployOpen, setDeployOpen] = useState(Boolean(search.deploy) && isAdmin);
  const closeDeploy = () => {
    setDeployOpen(false);
    // Drop ?deploy so a reload doesn't open the dialog again.
    if (search.deploy) void navigate({ to: "/fleet", search: {}, replace: true });
  };
  const [viewingJobId, setViewingJobId] = useState<string | null>(null);

  const list = clusters.data ?? [];
  const online = list.filter((c) => c.status === "online").length;
  const recentDeps = deployments.data ?? [];

  return (
    <Page>
      <PageHeader
        title="Fleet"
        description="Where your agents run: the built-in cluster, your own Kubernetes or Docker hosts, and managed cloud runtimes."
        actions={
          <RoleGate min="admin">
            <Button variant="primary" onClick={() => setDeployOpen(true)} data-testid="deploy-cluster-btn">
              <Plus /> Deploy cluster
            </Button>
          </RoleGate>
        }
      />
      <PageBody>
        <div className="grid grid-cols-1 gap-4 sm:grid-cols-3">
          <StatTile label="Clusters online" value={`${online} / ${list.length}`} />
          <StatTile
            label="Control plane"
            value={health.data?.status === "ok" ? "Healthy" : health.isError ? "Unreachable" : "…"}
            hint={health.data ? `Driver: ${health.data.driver}` : undefined}
          />
          <StatTile label="Harnesses" value={new Set(list.flatMap((c) => c.harnesses)).size} hint="Available across the fleet" />
        </div>
        <RefreshError q={clusters} what="clusters" />
        {clusters.isPending ? (
          <Skeleton className="h-40" />
        ) : clusters.isError && !clusters.data ? (
          <Card>
            <ErrorState error={clusters.error} what="clusters" onRetry={() => void clusters.refetch()} retrying={clusters.isFetching} />
          </Card>
        ) : list.length === 0 ? (
          <Card>
            <EmptyState
              icon={<Server />}
              title="No clusters registered"
              description="Deploy a cluster on GKE with gVisor, Kubernetes, Docker or a managed cloud runtime."
            />
          </Card>
        ) : (
          <div className="grid gap-4 md:grid-cols-2" data-testid="fleet-panel">
            {list.map((c) => (
              <Card key={c.id} data-testid={`cluster-card-${c.id}`}>
                <CardHeader
                  title={
                    <span className="flex flex-wrap items-center gap-2">
                      <Link to="/fleet/$clusterId" params={{ clusterId: c.id }} className="hover:underline" data-testid="cluster-link">
                        {c.name}
                      </Link>
                      <Badge tone="outline">{clusterModeLabel(c.mode)}</Badge>
                    </span>
                  }
                  description={<span className="font-mono text-xs">{c.id}</span>}
                  actions={
                    <Badge tone={clusterStatusTone(c.status)} dot>
                      {c.status}
                    </Badge>
                  }
                />
                <div className="flex flex-col gap-3 px-4 pb-4">
                  <KeyValue
                    items={[
                      ["Region", c.region],
                      ["Driver", <span className="font-mono text-xs">{c.driver}</span>],
                      ...(c.namespace ? [["Namespace", <span className="font-mono text-xs">{c.namespace}</span>] as [string, React.ReactNode]] : []),
                      ["Connected", relativeTime(c.connectedAt)],
                      ["Last heartbeat", relativeTime(c.lastSeenAt)],
                    ]}
                  />
                  <div className="flex flex-wrap items-center gap-1.5">
                    {c.harnesses.map((h) => (
                      <HarnessBadge key={h} harness={h} />
                    ))}
                    <Link
                      to="/fleet/$clusterId"
                      params={{ clusterId: c.id }}
                      className="ml-auto inline-flex items-center gap-1 text-xs text-accent-text hover:underline"
                    >
                      Details <ArrowRight className="size-3.5" />
                    </Link>
                  </div>
                </div>
              </Card>
            ))}
          </div>
        )}

        {recentDeps.length > 0 && (
          <section className="flex flex-col gap-3" data-testid="fleet-deployments">
            <SectionTitle>Recent cluster deployments</SectionTitle>
            <Card>
              <ul className="divide-y divide-line-subtle">
                {recentDeps.map((d) => (
                  <li key={d.id} className="flex flex-wrap items-center justify-between gap-3 px-4 py-3 text-[13px]">
                    <div className="flex min-w-0 flex-col gap-0.5">
                      <span className="flex flex-wrap items-center gap-2 font-medium text-fg">
                        {d.clusterName}
                        <Badge tone={d.status === "succeeded" ? "success" : d.status === "failed" ? "danger" : "info"} dot>
                          {d.status}
                        </Badge>
                        <Badge tone="outline" className="font-mono">
                          {d.target}
                        </Badge>
                        <Badge tone="outline">{d.mode === "control-plane" ? "Control-plane executed" : "Guided BYOC"}</Badge>
                        {d.dryRun && <Badge tone="warning">Dry run</Badge>}
                      </span>
                      <span className="font-mono text-xs text-fg-muted">
                        {d.id} · {d.region} · {relativeTime(d.createdAt)}
                      </span>
                    </div>
                    <Button size="sm" variant="secondary" onClick={() => setViewingJobId(d.id)} data-testid={`view-dep-logs-${d.clusterId}`}>
                      <Terminal /> View logs
                    </Button>
                  </li>
                ))}
              </ul>
            </Card>
          </section>
        )}

        <DeployClusterDialog open={deployOpen} onClose={closeDeploy} />
        <DeploymentLogsDialog jobId={viewingJobId} onClose={() => setViewingJobId(null)} />
      </PageBody>
    </Page>
  );
};

/* ============================================================================
 * Deploy / Connect Cluster Wizard Dialog
 * ========================================================================== */

const DeployClusterDialog: React.FC<{ open: boolean; onClose: () => void }> = ({ open, onClose }) => {
  const isOperator = useIsOperator();
  const deploy = useDeployCluster();
  const toast = useToast();

  const [target, setTarget] = useState<ClusterTarget>("gke-gvisor");
  // Helm runs on the control plane's network, so only its operator may deploy that way.
  const k8sMode = isOperator ? "control-plane" : "guided";
  const [mode, setMode] = useState<"control-plane" | "guided">(k8sMode);
  const [name, setName] = useState("");
  const [clusterId, setClusterId] = useState("");
  const [region, setRegion] = useState("us-central1");
  const [namespace, setNamespace] = useState("yaaf");
  const [runtimeClass, setRuntimeClass] = useState("gvisor");
  const [kubeconfig, setKubeconfig] = useState("");
  const [kubeContext, setKubeContext] = useState("");
  const [dryRun, setDryRun] = useState(false);

  // Cloud runtime fields
  const [endpoint, setEndpoint] = useState("");
  const [projectId, setProjectId] = useState("");
  const [engineSource, setEngineSource] = useState<"image" | "engine">("image");
  const [engineImage, setEngineImage] = useState("");
  const [serviceAccount, setServiceAccount] = useState("");
  const [engine, setEngine] = useState("");
  const [accountId, setAccountId] = useState("");
  const [subscriptionId, setSubscriptionId] = useState("");
  const [resourceGroup, setResourceGroup] = useState("");
  const [credentials, setCredentials] = useState("");

  const [result, setResult] = useState<DeployClusterResult | null>(null);
  const liveJob = useClusterDeployment(result?.deployment.id ?? null);
  const job: DeploymentJob | undefined = liveJob.data ?? result?.deployment;

  const meta = TARGET_META[target];
  const isCloud = meta.kind === "cloud";
  const isK8s = meta.kind === "k8s";
  const isVertex = target === "vertex-agent-engine";
  const createsEngine = isVertex && engineSource === "image";
  // A full resource name already says the project and region.
  const engineHasProject = isVertex && !createsEngine && engine.includes("/");

  const reset = () => {
    setResult(null);
    setName("");
    setClusterId("");
    setKubeconfig("");
    setKubeContext("");
    setEndpoint("");
    setProjectId("");
    setEngineImage("");
    setServiceAccount("");
    setEngine("");
    setAccountId("");
    setSubscriptionId("");
    setResourceGroup("");
    setCredentials("");
    setDryRun(false);
  };

  const close = () => {
    reset();
    onClose();
  };

  const handleTargetChange = (next: ClusterTarget) => {
    setTarget(next);
    setRegion(TARGET_META[next].defaultRegion);
    if (TARGET_META[next].kind === "cloud") {
      setMode("control-plane");
      return;
    }
    if (!isOperator) setMode("guided");
    setRuntimeClass(next === "gke-gvisor" ? "gvisor" : "");
  };

  const canSubmit = (() => {
    if (!name.trim()) return false;
    if (mode === "control-plane") {
      if (isK8s && !kubeconfig.trim()) return false;
      if (isVertex && !(createsEngine ? engineImage : engine).trim()) return false;
      if (isVertex && !projectId.trim() && !engineHasProject) return false;
      if (target === "azure-foundry" && !endpoint.trim() && !subscriptionId.trim()) return false;
    }
    return true;
  })();

  const submit = () => {
    deploy.mutate(
      {
        name: name.trim(),
        clusterId: clusterId.trim() || undefined,
        target,
        mode: isCloud ? "control-plane" : mode,
        region: region.trim() || meta.defaultRegion,
        namespace: isK8s ? namespace.trim() || "yaaf" : undefined,
        runtimeClass: isK8s ? runtimeClass.trim() || undefined : undefined,
        kubeconfig: isK8s && mode === "control-plane" ? kubeconfig : undefined,
        kubeContext: isK8s && mode === "control-plane" ? kubeContext.trim() || undefined : undefined,
        dryRun: isK8s && mode === "control-plane" ? dryRun : undefined,
        endpoint: isCloud && !isVertex ? endpoint.trim() || undefined : undefined,
        projectId: isVertex ? projectId.trim() || undefined : undefined,
        engineImage: createsEngine ? engineImage.trim() : undefined,
        serviceAccount: createsEngine ? serviceAccount.trim() || undefined : undefined,
        engine: isVertex && !createsEngine ? engine.trim() : undefined,
        accountId: target === "bedrock-agentcore" ? accountId.trim() || undefined : undefined,
        subscriptionId: target === "azure-foundry" ? subscriptionId.trim() || undefined : undefined,
        resourceGroup: target === "azure-foundry" ? resourceGroup.trim() || undefined : undefined,
        credentials: isCloud ? credentials.trim() || undefined : undefined,
      },
      {
        onSuccess: (res) => {
          setResult(res);
          toast({
            title: `Cluster ${res.cluster.name} deployment started`,
            description: `Status: ${res.deployment.status}`,
            tone: res.deployment.status === "failed" ? "danger" : "success",
          });
        },
        onError: (e) => toast({ title: "Deployment failed", description: friendlyMessage(e), tone: "danger" }),
      },
    );
  };

  return (
    <Dialog open={open} onOpenChange={(o) => !o && close()}>
      <DialogContent
        size="lg"
        title={result ? `Deployment: ${result.cluster.name}` : "Deploy or connect a cluster"}
        description={
          result
            ? `Cluster ID ${result.cluster.id} · ${result.deployment.target}`
            : isOperator
              ? "Let the control plane deploy an agent plane to Kubernetes or a cloud runtime, or get an install command to run yourself."
              : "Connect a managed cloud runtime, or get an install command for an agent plane on your own infrastructure."
        }
        data-testid="deploy-cluster-dialog"
        footer={
          result ? (
            <>
              <Button onClick={reset}>Deploy another</Button>
              <Button variant="primary" onClick={close} data-testid="deploy-done-btn">
                Done
              </Button>
            </>
          ) : (
            <>
              <Button onClick={close}>Cancel</Button>
              <Button
                variant="primary"
                disabled={!canSubmit}
                loading={deploy.isPending}
                onClick={submit}
                data-testid="submit-deploy-cluster-btn"
              >
                <Rocket /> {mode === "control-plane" || isCloud ? "Deploy cluster" : "Generate install config"}
              </Button>
            </>
          )
        }
      >
        {result && job ? (
          <div className="flex flex-col gap-4" data-testid="deploy-cluster-result">
            <div className="flex flex-wrap items-center gap-2 rounded-sm border border-line bg-subtle px-3 py-2.5 text-xs">
              <CheckCircle2 className="size-4 text-success" />
              <span className="font-medium text-fg">Deployment {job.id}</span>
              <Badge tone={job.status === "succeeded" ? "success" : job.status === "failed" ? "danger" : "info"} dot>
                {job.status}
              </Badge>
              {job.error && <span className="text-danger">{job.error}</span>}
            </div>

            {result.joinToken && (
              <div className="flex flex-col gap-1.5 rounded-sm border border-warning/40 bg-warning-subtle p-3">
                <span className="text-xs font-medium text-fg">Scoped cluster join token (shown once)</span>
                <div className="flex items-center gap-2">
                  <code className="min-w-0 flex-1 truncate rounded-xs bg-surface px-2 py-1 font-mono text-xs text-fg" data-testid="cluster-join-token">
                    {result.joinToken}
                  </code>
                  <CopyButton value={result.joinToken} label="Copy join token" />
                </div>
                <span className="text-xs text-fg-secondary">
                  The commands below read it from <code className="font-mono">YAAF_CLUSTER_TOKEN</code>. Run{" "}
                  <code className="font-mono">export YAAF_CLUSTER_TOKEN=&lt;token&gt;</code> first.
                </span>
              </div>
            )}

            {job.commands && Object.keys(job.commands).length > 0 && (
              <Tabs defaultValue={Object.keys(job.commands)[0]}>
                <TabsList>
                  {Object.keys(job.commands).map((k) => (
                    <TabsTrigger key={k} value={k} className="uppercase">
                      {k}
                    </TabsTrigger>
                  ))}
                </TabsList>
                {Object.entries(job.commands).map(([k, cmd]) => (
                  <TabsContent key={k} value={k}>
                    <div className="relative rounded-sm border border-line bg-canvas p-3">
                      <div className="absolute right-2 top-2">
                        <CopyButton value={cmd} label={`Copy ${k} command`} />
                      </div>
                      <pre className="overflow-x-auto pr-8 font-mono text-xs leading-relaxed text-fg-secondary">{cmd}</pre>
                    </div>
                  </TabsContent>
                ))}
              </Tabs>
            )}

            <div className="flex flex-col gap-1.5">
              <span className="text-xs font-medium text-fg-secondary">Deployment logs</span>
              <pre
                data-testid="deployment-logs"
                className="max-h-52 overflow-auto rounded-sm border border-line bg-canvas p-3 font-mono text-[11px] leading-relaxed text-fg-secondary"
              >
                {job.logs.join("\n")}
              </pre>
            </div>
          </div>
        ) : (
          <div className="flex flex-col gap-4">
            <div className="grid gap-4 md:grid-cols-2">
              <Field label="Target runtime" htmlFor="deploy-target">
                <Select
                  id="deploy-target"
                  data-testid="deploy-target-select"
                  value={target}
                  onChange={(e) => handleTargetChange(e.target.value as ClusterTarget)}
                >
                  {Object.entries(TARGET_META).map(([k, v]) => (
                    <option key={k} value={k}>
                      {v.label}
                    </option>
                  ))}
                </Select>
              </Field>
              {!isCloud && !isOperator ? (
                <Field label="Deployment mode" htmlFor="deploy-mode-guided">
                  <div className="flex h-8 items-center rounded-sm border border-line bg-subtle px-3 text-xs text-fg-secondary">
                    Guided: you run the install command
                  </div>
                </Field>
              ) : !isCloud ? (
                <Field label="Deployment mode" htmlFor="deploy-mode">
                  <Segmented
                    label="Deployment mode"
                    value={mode}
                    onChange={(v) => setMode(v as "control-plane" | "guided")}
                    options={[
                      { value: "control-plane", label: "Control plane", icon: <Cloud />, testId: "deploy-mode-cp" },
                      { value: "guided", label: "Guided BYOC", icon: <Terminal />, testId: "deploy-mode-guided" },
                    ]}
                  />
                </Field>
              ) : (
                <Field label="Deployment mode" htmlFor="deploy-mode-cloud">
                  <div className="flex h-8 items-center rounded-sm border border-line bg-subtle px-3 text-xs text-fg-secondary">
                    Control-plane-managed cloud runtime
                  </div>
                </Field>
              )}
            </div>

            <div className="grid gap-4 md:grid-cols-3">
              <Field label="Cluster name" htmlFor="deploy-name">
                <Input
                  id="deploy-name"
                  data-testid="deploy-cluster-name"
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                  placeholder="prod-gke-us-central"
                />
              </Field>
              <Field label="Region" htmlFor="deploy-region">
                <Input id="deploy-region" data-testid="deploy-cluster-region" className="font-mono" value={region} onChange={(e) => setRegion(e.target.value)} />
              </Field>
              <Field label="Cluster ID (optional)" htmlFor="deploy-id">
                <Input id="deploy-id" className="font-mono" value={clusterId} onChange={(e) => setClusterId(e.target.value)} placeholder="auto-generated" />
              </Field>
            </div>

            {isK8s && (
              <div className="grid gap-4 md:grid-cols-2">
                <Field label="Kubernetes namespace" htmlFor="deploy-ns">
                  <Input id="deploy-ns" className="font-mono" value={namespace} onChange={(e) => setNamespace(e.target.value)} />
                </Field>
                <Field label="RuntimeClass" htmlFor="deploy-rc" hint="On GKE Autopilot or Standard, use gvisor for kernel isolation.">
                  <Input id="deploy-rc" className="font-mono" value={runtimeClass} onChange={(e) => setRuntimeClass(e.target.value)} placeholder="gvisor" />
                </Field>
              </div>
            )}

            {isK8s && mode === "control-plane" && (
              <>
                <Field
                  label="Kubeconfig (write-only)"
                  htmlFor="deploy-kubeconfig"
                  hint="Kept in a private (0600) temporary file while Helm deploys, then deleted."
                >
                  <Textarea
                    id="deploy-kubeconfig"
                    data-testid="deploy-kubeconfig-input"
                    rows={4}
                    className="font-mono text-xs"
                    placeholder="apiVersion: v1&#10;clusters: ..."
                    value={kubeconfig}
                    onChange={(e) => setKubeconfig(e.target.value)}
                  />
                </Field>
                <div className="grid gap-4 md:grid-cols-2">
                  <Field label="Kube context (optional)" htmlFor="deploy-kctx">
                    <Input id="deploy-kctx" className="font-mono" value={kubeContext} onChange={(e) => setKubeContext(e.target.value)} placeholder="current-context" />
                  </Field>
                  <div className="rounded-sm border border-line-subtle bg-subtle px-3">
                    <SwitchRow
                      id="deploy-dry-run"
                      label="Dry-run preflight only"
                      description="Checks the kubeconfig and Helm values without changing the cluster."
                      checked={dryRun}
                      onCheckedChange={setDryRun}
                    />
                  </div>
                </div>
              </>
            )}

            {isCloud && (
              <>
                <div className="grid gap-4 md:grid-cols-2">
                  {target === "bedrock-agentcore" && (
                    <Field label="AWS Account ID" htmlFor="deploy-aws-acct">
                      <Input id="deploy-aws-acct" className="font-mono" value={accountId} onChange={(e) => setAccountId(e.target.value)} placeholder="123456789012" />
                    </Field>
                  )}
                  {isVertex && (
                    <>
                      <Field label="Google Cloud project ID" htmlFor="deploy-gcp-proj">
                        <Input id="deploy-gcp-proj" data-testid="deploy-project-id" className="font-mono" value={projectId} onChange={(e) => setProjectId(e.target.value)} placeholder="my-gcp-project" />
                      </Field>
                      <Field label="Engine" htmlFor="deploy-engine-source">
                        <Segmented
                          label="Engine"
                          value={engineSource}
                          onChange={(v) => setEngineSource(v as "image" | "engine")}
                          options={[
                            { value: "image", label: "Create new", testId: "deploy-engine-new" },
                            { value: "engine", label: "Use existing", testId: "deploy-engine-existing" },
                          ]}
                        />
                      </Field>
                      <div className="min-w-0 md:col-span-2">
                        <VertexSetupSteps
                          projectId={projectId.trim()}
                          region={region.trim()}
                          serviceAccount={serviceAccount.trim()}
                          credentials={credentials}
                          creates={createsEngine}
                        />
                      </div>
                      {createsEngine ? (
                        <>
                          <Field label="Workers image" htmlFor="deploy-engine-image" hint="The address deploy.sh --build-only printed.">
                            <Input id="deploy-engine-image" data-testid="deploy-engine-image" className="font-mono" value={engineImage} onChange={(e) => setEngineImage(e.target.value)} placeholder="us-central1-docker.pkg.dev/…" />
                          </Field>
                          <Field label="Agents' service account" htmlFor="deploy-engine-account" hint="Leave empty for Google's default Agent Engine identity.">
                            <Input id="deploy-engine-account" data-testid="deploy-engine-account" className="font-mono" value={serviceAccount} onChange={(e) => setServiceAccount(e.target.value)} placeholder="yaaf-agents@…" />
                          </Field>
                        </>
                      ) : (
                        <Field label="Engine name or ID" htmlFor="deploy-engine" hint="The engine deploy.sh printed. A full name also sets the project and region." className="md:col-span-2">
                          <Input id="deploy-engine" data-testid="deploy-engine-name" className="font-mono" value={engine} onChange={(e) => setEngine(e.target.value)} placeholder="projects/…/locations/…/reasoningEngines/…" />
                        </Field>
                      )}
                    </>
                  )}
                  {target === "azure-foundry" && (
                    <>
                      <Field label="Azure Subscription ID" htmlFor="deploy-az-sub">
                        <Input id="deploy-az-sub" className="font-mono" value={subscriptionId} onChange={(e) => setSubscriptionId(e.target.value)} />
                      </Field>
                      <Field label="Resource group" htmlFor="deploy-az-rg">
                        <Input id="deploy-az-rg" className="font-mono" value={resourceGroup} onChange={(e) => setResourceGroup(e.target.value)} />
                      </Field>
                    </>
                  )}
                  {!isVertex && (
                    <Field label="Runtime endpoint URL (optional)" htmlFor="deploy-endpoint" hint="If you set one, yaaf checks it before deploying.">
                      <Input id="deploy-endpoint" data-testid="deploy-endpoint-input" className="font-mono" placeholder="https://" value={endpoint} onChange={(e) => setEndpoint(e.target.value)} />
                    </Field>
                  )}
                </div>
                <Field
                  label={
                    isVertex
                      ? isOperator
                        ? "Service account key (optional, write-only)"
                        : "Service account key (required, write-only)"
                      : isOperator
                        ? "Cloud credentials JSON / IAM key (optional, write-only)"
                        : "Cloud credentials JSON / IAM key (required, write-only)"
                  }
                  htmlFor="deploy-cloud-creds"
                  hint={
                    isVertex
                      ? isOperator
                        ? "Only when the control plane runs outside Google Cloud. Stored encrypted. Leave empty to use its own service account."
                        : "Paste your own Google Cloud service account JSON key. Stored encrypted in your workspace vault."
                      : isOperator
                        ? "Stored encrypted in the vault (AES-256-GCM). Leave empty to use workload identity."
                        : "Paste your cloud credentials JSON or key. Stored encrypted in your workspace vault."
                  }
                >
                  <Textarea
                    id="deploy-cloud-creds"
                    data-testid="deploy-cloud-credentials"
                    rows={3}
                    className="font-mono text-xs"
                    placeholder='{"type":"service_account",...}'
                    value={credentials}
                    onChange={(e) => setCredentials(e.target.value)}
                  />
                </Field>
              </>
            )}
          </div>
        )}
      </DialogContent>
    </Dialog>
  );
};

const DeploymentLogsDialog: React.FC<{ jobId: string | null; onClose: () => void }> = ({ jobId, onClose }) => {
  const job = useClusterDeployment(jobId);
  return (
    <Dialog open={!!jobId} onOpenChange={(o) => !o && onClose()}>
      <DialogContent
        size="lg"
        title={job.data ? `Deployment logs: ${job.data.clusterName}` : "Deployment logs"}
        description={job.data ? `${job.data.id} · ${job.data.target} · ${job.data.status}` : undefined}
        footer={<Button onClick={onClose}>Close</Button>}
      >
        {job.isPending ? (
          <Skeleton className="h-40" />
        ) : job.data ? (
          <pre className="max-h-80 overflow-auto rounded-sm border border-line bg-canvas p-3 font-mono text-xs leading-relaxed text-fg-secondary">
            {job.data.logs.join("\n")}
          </pre>
        ) : null}
      </DialogContent>
    </Dialog>
  );
};
