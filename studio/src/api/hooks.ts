import { useRef } from "react";
import { useInfiniteQuery, useMutation, useQuery, useQueryClient, keepPreviousData } from "@tanstack/react-query";
import type {
  Bundle,
  WaitingApproval,
  AccountLimits,
  AgentRecord,
  AgentSpec,
  AgentTriggerInput,
  Work,
  WorkInput,
  WorkLimits,
  ChannelRoute,
  DeployClusterRequest,
  MCPServerRecord,
  MCPServerSpec,
  ModelProviderID,
  Role,
  RunRecord,
  OrgSSOConfig,
  SSOConfig,
  ToolPolicyRule,
  Workspace,
  WorkspaceToolGovernance,
  WebhookEventType,
  EvalCase,
  EvalTarget,
  SandboxEnvironmentInput,
  GitAccessInput,
  KnowledgeSourceInput,
} from "@yaaf-ai/react";
import { client, STUDIO_END_USER } from "./client";

export const qk = {
  me: ["me"] as const,
  health: ["health"] as const,
  agents: (archived = false) => ["agents", { archived }] as const,
  agent: (id: string) => ["agent", id] as const,
  threads: (f: object) => ["threads", f] as const,
  thread: (id: string) => ["thread", id] as const,
  threadEvents: (id: string) => ["thread-events", id] as const,
  runs: (f: object) => ["runs", f] as const,
  approvals: ["approvals"] as const,
  run: (id: string) => ["run", id] as const,
  runEvents: (id: string) => ["run-events", id] as const,
  accounts: (f: object) => ["accounts", f] as const,
  account: (id: string) => ["account", id] as const,
  audit: (f: object) => ["audit", f] as const,
  usage: ["usage"] as const,
  usageSeries: (f: object) => ["usage-series", f] as const,
  clusters: ["clusters"] as const,
  clusterDeployments: ["cluster-deployments"] as const,
  clusterDeployment: (id: string) => ["cluster-deployment", id] as const,
  mcpServers: ["mcp-servers"] as const,
  toolGovernance: ["tool-governance"] as const,
  secrets: ["secrets"] as const,
  webhooks: ["webhooks"] as const,
  traceExport: ["trace-export"] as const,
  sandboxEnvironments: ["sandbox-environments"] as const,
  gitAccess: ["git-access"] as const,
  evals: (agentId: string) => ["evals", agentId] as const,
  eval: (id: string) => ["eval", id] as const,
  modelProviders: ["model-providers"] as const,
  models: ["models"] as const,
  channels: ["channels"] as const,
  providers: ["oauth-providers"] as const,
  connections: ["connections", STUDIO_END_USER] as const,
  memory: ["memory"] as const,
  members: ["members"] as const,
  apiKeys: ["api-keys"] as const,
  connectedApps: ["connected-apps"] as const,
  workspace: ["workspace"] as const,
  workspaces: ["workspaces"] as const,
  sso: ["sso"] as const,
  oauthTemplates: ["oauth-templates"] as const,
  mcpGallery: ["mcp-gallery"] as const,
  bundleTemplates: ["bundle-templates"] as const,
  bundlePlan: (f: object) => ["bundle-plan", f] as const,
  schedules: (agentId = "") => ["schedules", agentId] as const,
  triggers: (agentId = "") => ["triggers", agentId] as const,
  jobs: ["jobs"] as const,
  knowledge: (id = "") => ["knowledge", id] as const,
  work: (id = "") => ["work", id] as const,
};

export const activeSpecOf = (rec: AgentRecord): AgentSpec =>
  rec.versions[String(rec.latestVersion)] ?? Object.values(rec.versions)[0];

// ------------------------------------------------------------------ reads

/** Current principal. `fresh` forces a network check on mount (the sign-in page must not trust cached data). */
export const useMe = (opts: { fresh?: boolean } = {}) =>
  useQuery({
    queryKey: qk.me,
    queryFn: () => client.getMe(),
    retry: false,
    staleTime: 60_000,
    ...(opts.fresh ? { refetchOnMount: "always" as const } : {}),
  });
/** Callers refresh qk.me, which carries the name. */
export const useRenameOrganization = () =>
  useMutation({ mutationFn: ({ orgId, name }: { orgId: string; name: string }) => client.renameOrganization(orgId, name) });
/** Control plane reachability: checked on load and window focus (no background polling so scale-to-zero deployments can idle). */
export const useHealth = () =>
  useQuery({ queryKey: qk.health, queryFn: () => client.getHealth(), refetchOnWindowFocus: true });
export const useAgents = (includeArchived = false) =>
  useQuery({ queryKey: qk.agents(includeArchived), queryFn: () => client.listAgents({ includeArchived }) });
/** Polled so a version published by someone else shows up in an open workspace. */
export const useAgent = (id: string) =>
  useQuery({ queryKey: qk.agent(id), queryFn: () => client.getAgent(id), refetchInterval: 15_000 });

export interface ThreadFilter {
  agentId?: string;
  accountId?: string;
  channel?: string;
  q?: string;
  limit?: number;
  offset?: number;
}
export const useThreads = (f: ThreadFilter = {}) =>
  useQuery({ queryKey: qk.threads(f), queryFn: () => client.queryThreads(f), placeholderData: keepPreviousData });
export const useThread = (id: string) =>
  useQuery({ queryKey: qk.thread(id), queryFn: () => client.getThread(id), refetchInterval: 5_000 });
export const useThreadEvents = (id: string) =>
  useQuery({ queryKey: qk.threadEvents(id), queryFn: () => client.listThreadEvents(id), refetchInterval: 5_000 });

export interface RunFilter {
  agentId?: string;
  accountId?: string;
  threadId?: string;
  status?: string;
  harness?: string;
  limit?: number;
  offset?: number;
}
export const useRuns = (f: RunFilter = {}) =>
  useQuery({ queryKey: qk.runs(f), queryFn: () => client.queryRuns(f), refetchInterval: 5_000, placeholderData: keepPreviousData });
/** Tool calls that wait for a person. Only developers and admins may list and answer them. */
// Calls answered from this page. The server's list can still hold one for a few seconds,
// until the run has recorded the answer, and it must not come back on screen meanwhile.
const answered = new Set<string>();
const approvalKey = (runId: string, callId: string) => `${runId}/${callId}`;
export const useApprovals = (enabled = true) =>
  useQuery({
    queryKey: qk.approvals,
    queryFn: async () => (await client.listApprovals()).filter((a) => !answered.has(approvalKey(a.runId, a.callId))),
    refetchInterval: 5_000,
    enabled,
  });
export const useAnswerApproval = () => {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ runId, callId, approved, reason }: { runId: string; callId: string; approved: boolean; reason?: string }) =>
      client.resolveApproval(runId, callId, approved, reason),
    // Take the answered call off the list now. The server's list can be a few seconds old.
    onSuccess: (_, { runId, callId }) => {
      answered.add(approvalKey(runId, callId));
      qc.setQueryData<WaitingApproval[]>(qk.approvals, (list) => list?.filter((a) => a.runId !== runId || a.callId !== callId));
    },
    onError: () => void qc.invalidateQueries({ queryKey: qk.approvals }),
  });
};
export const useRun = (id: string) =>
  useQuery({
    queryKey: qk.run(id),
    queryFn: () => client.getRun(id),
    refetchInterval: (q) => (q.state.data?.status === "running" ? 1_500 : false),
  });
const TERMINAL_EVENTS = new Set(["run.completed", "run.failed", "run.cancelled"]);
/** How long to keep polling for trailing events after the run record says it finished. */
const SETTLE_MS = 15_000;

/**
 * Run events. The run record can turn terminal before its last events (usage, run.completed)
 * are readable, so keep polling after the status settles until a terminal event arrives, or
 * give up after SETTLE_MS (older runs may never have one).
 */
export const useRunEvents = (id: string, status: RunRecord["status"] | undefined) => {
  const settledAt = useRef<number | null>(null);
  if (status && status !== "running" && settledAt.current === null) settledAt.current = Date.now();
  if (status === "running") settledAt.current = null;
  return useQuery({
    queryKey: qk.runEvents(id),
    queryFn: () => client.listRunEvents(id),
    refetchInterval: (q) => {
      if (!status || status === "running") return 1_500;
      if ((q.state.data ?? []).some((e) => TERMINAL_EVENTS.has(e.type))) return false;
      return settledAt.current !== null && Date.now() - settledAt.current < SETTLE_MS ? 1_500 : false;
    },
  });
};

export interface AuditFilter {
  actor?: string;
  /** Actor role. Sent as ?role=; servers that don't support it yet ignore it. */
  role?: string;
  action?: string;
  resource?: string;
  since?: string;
  until?: string;
  limit?: number;
  offset?: number;
}
// client.queryAudit forwards every defined option as a query param, so extra filters (role)
// reach the server even though its TypeScript signature predates them.
type AuditQueryOpts = Parameters<typeof client.queryAudit>[0];
export const useAudit = (f: AuditFilter, enabled = true) =>
  useQuery({
    queryKey: qk.audit(f),
    queryFn: async () => {
      const page = await client.queryAudit(f as AuditQueryOpts);
      // Until every server filters by role, also filter the returned page client-side.
      return f.role ? { ...page, items: page.items.filter((e) => e.role === f.role) } : page;
    },
    enabled,
    placeholderData: keepPreviousData,
  });

export const useUsageSummary = () =>
  useQuery({ queryKey: qk.usage, queryFn: () => client.getMeteringSummary(), refetchInterval: 15_000 });
export const useUsageSeries = (f: { groupBy?: "agent" | "harness" | "model" | "cluster" | "account"; bucket?: "minute" | "hour" | "day"; since?: string; agentId?: string; accountId?: string }) =>
  useQuery({ queryKey: qk.usageSeries(f), queryFn: () => client.getUsageTimeseries(f), refetchInterval: 15_000 });

export const useClusters = (enabled = true) =>
  useQuery({ queryKey: qk.clusters, queryFn: () => client.listClusters(), refetchInterval: 10_000, enabled });
export const useClusterDeployments = () =>
  useQuery({ queryKey: qk.clusterDeployments, queryFn: () => client.listClusterDeployments(), refetchInterval: 5_000 });
export const useVertexSetup = (enabled: boolean) =>
  useQuery({ queryKey: ["vertex-setup"], queryFn: () => client.getVertexSetup(), enabled });
export const useClusterDeployment = (id: string | null) =>
  useQuery({
    queryKey: qk.clusterDeployment(id ?? ""),
    queryFn: () => client.getClusterDeployment(id!),
    enabled: Boolean(id),
    refetchInterval: (q) => (q.state.data?.status === "running" || q.state.data?.status === "pending" ? 1_500 : false),
  });
export const useMCPServers = () => useQuery({ queryKey: qk.mcpServers, queryFn: () => client.listMCPServers() });
export const useToolGovernance = () => useQuery({ queryKey: qk.toolGovernance, queryFn: () => client.getToolGovernance() });
export const useSecrets = (enabled = true) =>
  useQuery({ queryKey: qk.secrets, queryFn: () => client.listSecrets(), enabled });
/** Harnesses with suggested models, defaults and whether each can run now. */
export const useModelCatalog = () => useQuery({ queryKey: qk.models, queryFn: () => client.listModels(), staleTime: 30_000 });
export const useModelProviders = () =>
  useQuery({ queryKey: qk.modelProviders, queryFn: () => client.listModelProviders() });
export const useChannels = () => useQuery({ queryKey: qk.channels, queryFn: () => client.listChannels() });
export const useOAuthProviders = () => useQuery({ queryKey: qk.providers, queryFn: () => client.getOAuthProviders() });
export const useConnections = (enabled = true) =>
  useQuery({ queryKey: qk.connections, queryFn: () => client.listUserConnections(STUDIO_END_USER), enabled });
export const useMemory = () => useQuery({ queryKey: qk.memory, queryFn: () => client.listMemory() });
export const useMembers = () => useQuery({ queryKey: qk.members, queryFn: () => client.listMembers() });
export const useConnectedApps = () => useQuery({ queryKey: qk.connectedApps, queryFn: () => client.listConnectedApps() });
export const useApiKeys = (enabled: boolean) => useQuery({ queryKey: qk.apiKeys, queryFn: () => client.listAPIKeys(), enabled });
export const useWorkspace = () => useQuery({ queryKey: qk.workspace, queryFn: () => client.getWorkspace() });
export const useWorkspaces = () => useQuery({ queryKey: qk.workspaces, queryFn: () => client.listWorkspaces(), staleTime: 60_000 });
export const useSSOConfig = () => useQuery({ queryKey: qk.sso, queryFn: () => client.getSSOConfig() });

export const useAccounts = (f: { q?: string; limit?: number; offset?: number } = {}) =>
  useQuery({ queryKey: qk.accounts(f), queryFn: () => client.listAccounts(f), refetchInterval: 30_000, placeholderData: keepPreviousData });
/** Every account, to choose one from. It changes rarely, so it is read rarely. */
export const useAccountChoices = () => {
  const f = { limit: 500 };
  return useQuery({ queryKey: qk.accounts(f), queryFn: () => client.listAccounts(f), staleTime: 5 * 60_000 });
};
export const useAccount = (id: string) => useQuery({ queryKey: qk.account(id), queryFn: () => client.getAccount(id), refetchInterval: 30_000 });

// ------------------------------------------------------------------ writes

function useInvalidate() {
  const qc = useQueryClient();
  return (...keys: readonly unknown[][]) => Promise.all(keys.map((k) => qc.invalidateQueries({ queryKey: k })));
}

function putAgent(qc: ReturnType<typeof useQueryClient>, rec: AgentRecord) {
  qc.setQueryData(qk.agent(rec.id), rec);
  void qc.invalidateQueries({ queryKey: ["agents"] });
  void qc.invalidateQueries({ queryKey: ["audit"] });
}

export function useCreateAgent() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (spec: AgentSpec) => client.createAgent(spec),
    onSuccess: (rec) => putAgent(qc, rec),
  });
}

export function usePublishVersion(agentId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ spec, note }: { spec: AgentSpec; note: string }) => client.updateAgent(agentId, spec, note),
    onSuccess: (rec) => putAgent(qc, rec),
  });
}

export function usePromote(agentId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: ({ env, version, note }: { env: string; version: number; note: string }) =>
      client.promoteAgent(agentId, env, version, note),
    onSuccess: (rec) => putAgent(qc, rec),
  });
}

export function useArchiveAgent(agentId: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (archived: boolean) => client.setAgentArchived(agentId, archived),
    onSuccess: (rec) => putAgent(qc, rec),
  });
}

export function useCancelRun() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (runId: string) => client.cancelRun(runId),
    onSuccess: (rec) => {
      qc.setQueryData(qk.run(rec.id), rec);
      void qc.invalidateQueries({ queryKey: ["runs"] });
    },
  });
}

export function useDeleteAgent() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (agentId: string) => client.deleteAgent(agentId),
    onSuccess: () => inv(["agents"], ["audit"], ["threads"]),
  });
}

export function useCreateThread() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: ({ agentId, endUserId }: { agentId: string; endUserId?: string }) =>
      client.createThread(agentId, endUserId ?? STUDIO_END_USER),
    onSuccess: () => inv(["threads"]),
  });
}

export function useInviteMember() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: ({ email, role }: { email: string; role: Role }) => client.inviteMember(email, role),
    onSuccess: () => inv(["members"], ["audit"]),
  });
}

export function useAnswerInvitation() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: ({ id, answer }: { id: string; answer: "accept" | "decline" }) => client.answerInvitation(id, answer),
    onSettled: () => inv(["me"], ["workspaces"]),
  });
}

export function useUpdateMemberRole() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: ({ id, role }: { id: string; role: Role }) => client.updateMemberRole(id, role),
    onSuccess: () => inv(["members"], ["audit"], ["me"]),
  });
}

export function useRemoveMember() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (id: string) => client.removeMember(id),
    onSuccess: () => inv(["members"], ["audit"]),
  });
}

export function useCreateApiKey() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: ({ name, role }: { name: string; role: Role }) => client.createAPIKey(name, role),
    onSuccess: () => inv(["api-keys"], ["audit"]),
  });
}

export function useDisconnectApp() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (id: string) => client.disconnectApp(id),
    onSuccess: () => inv(["connected-apps"], ["audit"]),
  });
}

export function useRevokeApiKey() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (id: string) => client.revokeAPIKey(id),
    onSuccess: () => inv(["api-keys"], ["audit"]),
  });
}

export function useUpdateWorkspace() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (ws: Partial<Workspace>) => client.updateWorkspace(ws),
    onSuccess: () => inv(["workspace"], ["workspaces"], ["me"], ["audit"], ["spend"], ["accounts"], ["account"]),
  });
}

export function useUpdateAccount() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: ({ id, ...patch }: { id: string; name?: string; limits?: AccountLimits }) => client.updateAccount(id, patch),
    onSuccess: (a) => inv(["accounts"], ["account", a.id], ["audit"]),
  });
}

/** The deleted account's own query is left alone, or its page would show "not found" before it closes. */
export function useDeleteAccount() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (id: string) => client.deleteAccount(id),
    onSuccess: () => inv(["accounts"], ["threads"], ["runs"], ["audit"]),
  });
}

export function useDeleteEndUser() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: ({ id, accountId }: { id: string; accountId?: string }) => client.deleteEndUser(id, accountId),
    onSuccess: () => inv(["threads"], ["runs"], ["audit"]),
  });
}

export function useCreateWorkspace() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (ws: { name: string; id?: string; defaultHarness?: string; defaultModel?: string; retentionDays?: number }) =>
      client.createWorkspace(ws),
    onSuccess: () => inv(["workspaces"], ["audit"]),
  });
}

export function useDeleteWorkspace() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (id: string) => client.deleteWorkspace(id),
    onSuccess: () => inv(["workspaces"], ["workspace"], ["me"], ["audit"]),
  });
}

export function useUpdateSSO() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (cfg: Partial<SSOConfig>) => client.updateSSOConfig(cfg),
    onSuccess: () => inv(["sso"], ["me"], ["audit"]),
  });
}

export const useOrgSSO = (orgId: string) => useQuery({ queryKey: ["sso", orgId], queryFn: () => client.getOrgSSO(orgId) });

/** Runs a change to an organization's single sign-on, then reloads what depends on it. */
export function useOrgSSOChange(orgId: string) {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (
      a:
        | { do: "save"; config: Partial<OrgSSOConfig> }
        | { do: "add-domain" | "verify-domain" | "remove-domain"; domain: string },
    ) => {
      switch (a.do) {
        case "save":
          return client.updateOrgSSO(orgId, a.config);
        case "add-domain":
          return client.addOrgDomain(orgId, a.domain);
        case "verify-domain":
          return client.verifyOrgDomain(orgId, a.domain);
        case "remove-domain":
          return client.removeOrgDomain(orgId, a.domain);
      }
    },
    onSuccess: () => inv(["sso"], ["me"], ["audit"]),
  });
}

export function useCreateOrgSCIMToken(orgId: string) {
  const inv = useInvalidate();
  return useMutation({ mutationFn: () => client.createOrgSCIMToken(orgId), onSuccess: () => inv(["sso"], ["audit"]) });
}

export function useRevokeOrgSCIMToken(orgId: string) {
  const inv = useInvalidate();
  return useMutation({ mutationFn: () => client.revokeOrgSCIMToken(orgId), onSuccess: () => inv(["sso"], ["audit"]) });
}

/** The workspace's own accounts at its OAuth providers. */
export const useWorkspaceConnections = () =>
  useQuery({ queryKey: ["workspace-connections"], queryFn: () => client.listWorkspaceConnections() });

/** Starts the sign-in for the workspace's account and gives the address to open. */
export function useConnectWorkspaceAccount() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (provider: string) => client.connectWorkspaceAccount(provider),
    onSuccess: () => inv(["audit"]),
  });
}

export function useDisconnectWorkspaceAccount() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (provider: string) => client.disconnectWorkspaceAccount(provider),
    onSuccess: () => inv(["workspace-connections"], ["audit"]),
  });
}

export function useDisconnectProvider() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (provider: string) => client.disconnectUserConnection(STUDIO_END_USER, provider),
    onSuccess: () => inv(["connections"]),
  });
}

export function useConfigureChannel() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (
      a:
        | {
            channel: "slack";
            signingSecret?: string;
            botToken?: string;
            appToken?: string;
            socketMode?: boolean;
            defaultAgentId: string;
            apiBaseUrl?: string;
          }
        | {
            channel: "teams";
            appId: string;
            appPassword?: string;
            tenantId?: string;
            openIdMetadataUrl?: string;
            requireRs256?: boolean;
            defaultAgentId: string;
          },
    ) => {
      if (a.channel === "slack") {
        const { channel: _c, ...cfg } = a;
        return client.configureSlack(cfg);
      }
      const { channel: _c, ...cfg } = a;
      return client.configureTeams(cfg);
    },
    onSuccess: () => inv(["channels"]),
  });
}

export function useDisconnectChannel() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (channel: "slack" | "teams") => client.disconnectChannel(channel),
    onSuccess: () => inv(["channels"], ["audit"]),
  });
}

/** Link Slack channels or Teams channels/teams to specific agents. */
export function useUpdateChannelRoutes() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (a: { channel: "slack" | "teams"; defaultAgentId?: string; routes: ChannelRoute[] }) =>
      client.updateChannelRoutes(a.channel, { defaultAgentId: a.defaultAgentId, routes: a.routes }),
    onSuccess: () => inv(["channels"]),
  });
}

/** Choose, or with "" turn off, the Slack channel that hears about waiting approvals. */
export function useSetSlackApprovalsChannel() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (channel: string) => client.setSlackApprovalsChannel(channel),
    onSuccess: () => inv(["channels"], ["audit"]),
  });
}

// ------------------------------------------------------------------ MCP, governance & secrets

export function useCreateMCPServer() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (req: Parameters<typeof client.createMCPServer>[0]) => client.createMCPServer(req),
    onSuccess: () => inv(["mcp-servers"], ["audit"]),
  });
}

export function useUpdateMCPServer() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: ({ id, patch }: { id: string; patch: Partial<MCPServerRecord> }) => client.updateMCPServer(id, patch),
    onSuccess: () => inv(["mcp-servers"], ["audit"]),
  });
}

export function useGrantMCPServerAccess() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: ({ id, agentId }: { id: string; agentId: string }) => client.grantMCPServerAccess(id, agentId),
    onSuccess: () => inv(["mcp-servers"], ["audit"]),
  });
}

export function useDeleteMCPServer() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (id: string) => client.deleteMCPServer(id),
    onSuccess: () => inv(["mcp-servers"], ["audit"]),
  });
}

export function useDiscoverMCPServer() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (id: string) => client.discoverMCPServer(id),
    onSuccess: () => inv(["mcp-servers"], ["audit"]),
  });
}

export function useTestMCPServer() {
  return useMutation({
    mutationFn: (req: { url: string; auth: MCPServerSpec["auth"] }) => client.testMCPServer(req),
  });
}

export function useUpdateToolGovernance() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (cfg: WorkspaceToolGovernance) => client.updateToolGovernance(cfg),
    onSuccess: () => inv(["tool-governance"], ["audit"]),
  });
}

export function useSimulateToolPolicy() {
  return useMutation({
    mutationFn: (req: { toolName: string; command?: string; agentId?: string; agentRules?: ToolPolicyRule[] }) => client.simulateToolPolicy(req),
  });
}

export function useStoreSecret() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (req: { name: string; value: string; description?: string }) => client.storeSecret(req),
    onSuccess: () => inv(["secrets"], ["audit"]),
  });
}

export function useDeleteSecret() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (name: string) => client.deleteSecret(name),
    onSuccess: () => inv(["secrets"], ["audit"]),
  });
}

export function useUpdateModelProvider() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: ({
      provider,
      patch,
    }: {
      provider: ModelProviderID;
      patch: { enabled?: boolean; baseUrl?: string; defaultModel?: string; apiKey?: string; clearApiKey?: boolean };
    }) => client.updateModelProvider(provider, patch),
    onSuccess: () => inv(["model-providers"], ["models"], ["audit"]),
  });
}

export function useTestModelProvider() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: ({ provider, override }: { provider: ModelProviderID; override?: { baseUrl?: string; apiKey?: string } }) =>
      client.testModelProvider(provider, override),
    onSuccess: () => inv(["model-providers"], ["models"]),
  });
}

export function useRegisterOAuthProvider() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (cfg: Parameters<typeof client.registerOAuthProvider>[0]) => client.registerOAuthProvider(cfg),
    onSuccess: () => inv(["oauth-providers"], ["audit"]),
  });
}

export function useDeleteOAuthProvider() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (name: string) => client.deleteOAuthProvider(name),
    onSuccess: () => inv(["oauth-providers"], ["audit"]),
  });
}

// ------------------------------------------------------------------ Fleet deployment & lifecycle

export function useDeployCluster() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (req: DeployClusterRequest) => client.deployCluster(req),
    onSuccess: () => inv(["clusters"], ["cluster-deployments"], ["audit"]),
  });
}

export function useDrainCluster() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: ({ id, draining }: { id: string; draining: boolean }) => client.drainCluster(id, draining),
    onSuccess: () => inv(["clusters"], ["audit"]),
  });
}

export function useRotateClusterToken() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (id: string) => client.rotateClusterToken(id),
    onSuccess: () => inv(["audit"]),
  });
}

export function useDeleteCluster() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (id: string) => client.deleteCluster(id),
    onSuccess: () => inv(["clusters"], ["cluster-deployments"], ["audit"]),
  });
}

// ------------------------------------------------------------------ webhooks & evals

export const useWebhooks = (enabled = true) => useQuery({ queryKey: qk.webhooks, queryFn: () => client.listWebhooks(), enabled });

export function useCreateWebhook() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (req: { url: string; events?: WebhookEventType[]; description?: string }) => client.createWebhook(req),
    onSuccess: () => inv(["webhooks"], ["audit"]),
  });
}

export function useDeleteWebhook() {
  const inv = useInvalidate();
  return useMutation({ mutationFn: (id: string) => client.deleteWebhook(id), onSuccess: () => inv(["webhooks"], ["audit"]) });
}

export function useTestWebhook() {
  return useMutation({ mutationFn: (id: string) => client.testWebhook(id) });
}

export const useSandboxEnvironments = () => useQuery({ queryKey: qk.sandboxEnvironments, queryFn: () => client.listSandboxEnvironments() });

export function useSaveSandboxEnvironment() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: ({ id, input }: { id?: string; input: SandboxEnvironmentInput }) => client.saveSandboxEnvironment(input, id),
    onSuccess: () => inv(["sandbox-environments"], ["audit"]),
  });
}

export function useDeleteSandboxEnvironment() {
  const inv = useInvalidate();
  return useMutation({ mutationFn: (id: string) => client.deleteSandboxEnvironment(id), onSuccess: () => inv(["sandbox-environments"], ["audit"]) });
}

export function useRebuildSandboxEnvironment() {
  const inv = useInvalidate();
  return useMutation({ mutationFn: (id: string) => client.rebuildSandboxEnvironment(id), onSuccess: () => inv(["sandbox-environments"], ["audit"]) });
}

export const useGitAccess = () => useQuery({ queryKey: qk.gitAccess, queryFn: () => client.listGitAccess() });

export function useSaveGitAccess() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: ({ id, input }: { id?: string; input: GitAccessInput }) => client.saveGitAccess(input, id),
    onSuccess: () => inv(["git-access"], ["audit"]),
  });
}

export function useDeleteGitAccess() {
  const inv = useInvalidate();
  return useMutation({ mutationFn: (id: string) => client.deleteGitAccess(id), onSuccess: () => inv(["git-access"], ["audit"]) });
}

export function useTestGitAccess() {
  return useMutation({ mutationFn: ({ id, repository }: { id: string; repository: string }) => client.testGitAccess(id, repository) });
}

export const useGitHubAppEvents = (id: string) =>
  useQuery({ queryKey: ["git-access-events", id], queryFn: () => client.getGitHubAppEvents(id), retry: false });

export function useSetGitHubAppEvents() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: ({ id, replace }: { id: string; replace: boolean }) => client.setGitHubAppEvents(id, replace),
    onSuccess: () => inv(["git-access-events"], ["audit"]),
  });
}

export const useTraceExport = () => useQuery({ queryKey: qk.traceExport, queryFn: () => client.getTraceExport() });

export function useUpdateTraceExport() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (req: Parameters<typeof client.updateTraceExport>[0]) => client.updateTraceExport(req),
    onSuccess: () => inv(["trace-export"], ["audit"]),
  });
}

export function useDeleteTraceExport() {
  const inv = useInvalidate();
  return useMutation({ mutationFn: () => client.deleteTraceExport(), onSuccess: () => inv(["trace-export"], ["audit"]) });
}

export function useTestTraceExport() {
  const inv = useInvalidate();
  return useMutation({ mutationFn: () => client.testTraceExport(), onSettled: () => inv(["trace-export"]) });
}

export const useEvals = (agentId = "") =>
  useQuery({
    queryKey: qk.evals(agentId),
    queryFn: () => client.listEvals(agentId),
    refetchInterval: (q) => ((q.state.data ?? []).some((e) => e.status === "running") ? 3000 : false),
  });

export const useEval = (id: string) =>
  useQuery({
    queryKey: qk.eval(id),
    queryFn: () => client.getEval(id),
    enabled: !!id,
    refetchInterval: (q) => (q.state.data?.status === "running" ? 2000 : false),
  });

export function useCreateEval() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (req: { agentId: string; name?: string; cases: EvalCase[]; targets?: EvalTarget[] }) => client.createEval(req),
    onSuccess: () => inv(["evals"], ["runs"], ["usage"]),
  });
}

export const useSpend = () => useQuery({ queryKey: ["spend"], queryFn: () => client.getSpend(), refetchInterval: 30_000 });

// ------------------------------------------------------------------ schedules, jobs, OAuth templates & vault rotation

export const useOAuthTemplates = () =>
  useQuery({
    queryKey: qk.oauthTemplates,
    queryFn: () => client.listOAuthTemplates(),
    staleTime: 10 * 60_000,
  });

export const useMCPGallery = (enabled = true) =>
  useQuery({
    queryKey: qk.mcpGallery,
    queryFn: () => client.listMCPGallery(),
    staleTime: 10 * 60_000,
    enabled,
  });

export const useBundleTemplates = () =>
  useQuery({ queryKey: qk.bundleTemplates, queryFn: () => client.listBundleTemplates(), staleTime: 10 * 60_000 });

/** The bundles this workspace has applied. */
export const useAppliedBundles = () => useQuery({ queryKey: ["bundles", "applied"], queryFn: () => client.listBundles() });

type BundleInput = { bundle: Bundle; answers: Record<string, string>; runtime: { harness: string; model: string } };

/** What applying a bundle would do. Nothing changes. */
export const useBundlePlan = (input: BundleInput | undefined) =>
  useQuery({
    queryKey: qk.bundlePlan(input ?? {}),
    queryFn: () => client.applyBundle(input!.bundle, { answers: input!.answers, runtime: input!.runtime, dryRun: true }),
    enabled: Boolean(input),
    retry: false,
    staleTime: 0,
  });

export function useApplyBundle() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (input: BundleInput) => client.applyBundle(input.bundle, { answers: input.answers, runtime: input.runtime }),
    onSettled: () => {
      // An apply that failed half way has still made what came before the failure.
      void qc.invalidateQueries({ queryKey: ["agents"] });
      void qc.invalidateQueries({ queryKey: qk.mcpServers });
      void qc.invalidateQueries({ queryKey: ["schedules"] });
      void qc.invalidateQueries({ queryKey: ["bundle-plan"] });
      void qc.invalidateQueries({ queryKey: ["bundles"] });
    },
  });
}

export const useSchedules = (agentId = "") =>
  useQuery({
    queryKey: qk.schedules(agentId),
    queryFn: () => client.listSchedules(agentId || undefined),
  });

export function useCreateSchedule() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (req: Parameters<typeof client.createSchedule>[0]) => client.createSchedule(req),
    onSuccess: () => inv(["schedules"], ["audit"]),
  });
}

export function useToggleSchedule() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: ({ id, enabled }: { id: string; enabled: boolean }) => client.setScheduleEnabled(id, enabled),
    onSuccess: () => inv(["schedules"]),
  });
}

export function useDeleteSchedule() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (id: string) => client.deleteSchedule(id),
    onSuccess: () => inv(["schedules"], ["audit"]),
  });
}

export const useTriggers = (agentId: string) =>
  useQuery({
    queryKey: qk.triggers(agentId),
    queryFn: () => client.listTriggers(agentId),
  });

/** Creates a trigger, or changes the one with the id. */
export function useSaveTrigger() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: ({ id, ...input }: AgentTriggerInput & { id?: string }) =>
      id ? client.updateTrigger(id, input) : client.createTrigger(input),
    gcTime: 0, // the answer can have a secret
    onSuccess: () => inv(["triggers"], ["audit"]),
  });
}

export function useRenewTriggerSecret() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (id: string) => client.renewTriggerSecret(id),
    gcTime: 0,
    onSuccess: () => inv(["triggers"], ["audit"]),
  });
}

export function useDeleteTrigger() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (id: string) => client.deleteTrigger(id),
    onSuccess: () => inv(["triggers"], ["audit"]),
  });
}

export const useTestTrigger = () =>
  useMutation({ mutationFn: ({ id, event }: { id: string; event: unknown }) => client.testTrigger(id, event) });

/** How many pieces of work the board shows at most, the newest first. */
export const WORK_SHOWN = { open: 500, closed: 50 };
/** The workspace's pieces of work, without their messages and runs. */
export function useWorkList() {
  const qc = useQueryClient();
  return useQuery({
    queryKey: qk.work(),
    queryFn: async () => {
      const last = qc.getQueryData<{ open: Work[]; closed: Work[]; closedAt: number }>(qk.work());
      const open = await client.listWork({ closed: false, limit: WORK_SHOWN.open });
      const has = (list: Work[], w: Work) => list.some((o) => o.id === w.id);
      // Closed work rarely changes, so it is read again after a minute, or if some was closed or goes on.
      const same = last && Date.now() - last.closedAt < 60_000 && last.open.every((w) => has(open, w)) && !last.closed.some((w) => has(open, w));
      if (same) return { ...last, open };
      const closed = await client.listWork({ closed: true, limit: WORK_SHOWN.closed });
      return { open: open.filter((w) => !has(closed, w)), closed, closedAt: Date.now() };
    },
    select: (d) => [...d.open, ...d.closed],
    refetchInterval: 5_000,
  });
}
export const useWork = (id: string) =>
  useQuery({
    queryKey: qk.work(id),
    queryFn: () => client.getWork(id),
    refetchInterval: (q) => (q.state.data?.status === "done" || q.state.data?.status === "cancelled" ? 15_000 : 3_000),
  });
export function useStartWork() {
  const inv = useInvalidate();
  return useMutation({ mutationFn: (w: WorkInput) => client.startWork(w), onSuccess: () => inv(["work"], ["audit"]) });
}
export type WorkChange = { message: string } | { close: "done" | "cancel" } | { limits: Partial<WorkLimits> };
export function useChangeWork(id: string) {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (c: WorkChange) =>
      "message" in c ? client.sendWorkMessage(id, c.message) : "limits" in c ? client.setWorkLimits(id, c.limits) : c.close === "done" ? client.finishWork(id) : client.cancelWork(id),
    onSettled: () => inv(["work"], ["audit"]),
  });
}

export const useCollections = () => useQuery({ queryKey: qk.knowledge(), queryFn: () => client.listCollections() });
export const useCollection = (id: string) => useQuery({ queryKey: qk.knowledge(id), queryFn: () => client.getCollection(id), refetchInterval: (q) => (q.state.data?.sources.some((s) => s.sync?.running) ? 2_000 : 60_000) });
export function useSaveCollection() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: ({ id, ...input }: { id?: string; name: string; description: string }) => (id ? client.updateCollection(id, input) : client.createCollection(input)),
    onSuccess: () => inv(["knowledge"], ["audit"]),
  });
}
export function useDeleteCollection() {
  const inv = useInvalidate();
  return useMutation({ mutationFn: (id: string) => client.deleteCollection(id), onSuccess: () => inv(["knowledge", ""], ["audit"]) });
}
export function useCreateSource(collection: string) {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (input: KnowledgeSourceInput) => client.createKnowledgeSource(collection, input),
    onSuccess: () => inv(["knowledge"], ["audit"]),
  });
}
export function useRefreshSource(collection: string) {
  const inv = useInvalidate();
  return useMutation({ mutationFn: (id: string) => client.refreshKnowledgeSource(collection, id), onSuccess: () => inv(["knowledge"], ["audit"]) });
}
export function useDeleteSource(collection: string) {
  const inv = useInvalidate();
  return useMutation({ mutationFn: (id: string) => client.deleteKnowledgeSource(collection, id), onSuccess: () => inv(["knowledge"], ["audit"]) });
}
/** `version` changes when the documents may have, for a source that yaaf fills. */
export const useDocuments = (collection: string, source: string, version = "") =>
  useInfiniteQuery({
    queryKey: ["knowledge", collection, source, { version }],
    placeholderData: keepPreviousData,
    queryFn: ({ pageParam }) => client.listDocuments(collection, source, { after: pageParam || undefined, limit: 50 }),
    initialPageParam: "",
    getNextPageParam: (last) => last.next,
  });
export const useDocument = (collection: string, source: string, id: string) =>
  useQuery({ queryKey: ["knowledge", collection, source, id], queryFn: () => client.getDocument(collection, source, id) });
/** Uploads files one after the other. A file that is refused doesn't stop the others. */
export function useUploadDocuments(collection: string, source: string) {
  const inv = useInvalidate();
  const qc = useQueryClient();
  return useMutation({
    mutationFn: async (files: File[]) => {
      const failed: { name: string; error: unknown }[] = [];
      for (const f of files) await client.putDocument(collection, source, { name: f.name, body: f }).catch((error: unknown) => failed.push({ name: f.name, error }));
      return failed;
    },
    onSettled: async () => {
      // A list that is still loading for the first time isn't read again, and may be from before.
      await qc.cancelQueries({ queryKey: ["knowledge", collection] });
      await inv(["knowledge"], ["audit"]);
    },
  });
}
export function useDeleteDocument(collection: string, source: string) {
  const inv = useInvalidate();
  return useMutation({ mutationFn: (id: string) => client.deleteDocument(collection, source, id), onSuccess: () => inv(["knowledge"], ["audit"]) });
}
export const useSearchCollection = (id: string) =>
  useMutation({ mutationFn: (input: { query: string; accountId?: string; repositories?: string[] }) => client.searchCollection(id, input) });

export const useJobs = () =>
  useQuery({
    queryKey: qk.jobs,
    queryFn: () => client.listJobs(),
    refetchInterval: 10_000,
  });

export function useRotateVaultKey() {
  const inv = useInvalidate();
  return useMutation({
    mutationFn: (req: { keyVersion: string }) => client.rotateVaultKey(req),
    onSuccess: () => inv(["audit"]),
  });
}
