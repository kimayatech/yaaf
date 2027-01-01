export type ToolPolicyAction = "allow" | "warn" | "approve" | "block";

export interface ToolPolicyRule {
  id?: string;
  pattern: string;
  /** Limits a rule for the shell (`workspace:bash`) to the commands that match, such as `git push`. */
  command?: string;
  action: ToolPolicyAction;
  reason?: string;
  scope?: "workspace" | "agent" | "legacy";
  enabled?: boolean;
}

export interface ToolPolicyDecision {
  action: ToolPolicyAction;
  matchedRule?: ToolPolicyRule;
  reason?: string;
  source?: string;
}

export interface DiscoveredMCPTool {
  name: string;
  description?: string;
  inputSchema?: Record<string, unknown>;
}

export interface MCPServerRecord {
  id: string;
  name: string;
  description?: string;
  url: string;
  transport: string;
  auth: MCPServerSpec["auth"];
  enabled: boolean;
  accessMode: "opt-in" | "all";
  allowedAgentIds?: string[];
  discoveredTools?: DiscoveredMCPTool[];
  lastCheckedAt?: string;
  lastStatus?: "healthy" | "error" | "untested";
  lastError?: string;
  lastLatencyMs?: number;
  createdAt: string;
  updatedAt: string;
}

export interface WorkspaceToolGovernance {
  allowCustomMcpServers: boolean;
  defaultAction: ToolPolicyAction;
  rules: ToolPolicyRule[];
  updatedAt?: string;
}

export interface WorkspaceSecretSummary {
  name: string;
  description?: string;
  updatedAt: string;
}

export type ModelProviderID = "anthropic" | "openai" | "pi" | "google";

export interface ModelProviderConfig {
  provider: ModelProviderID;
  displayName: string;
  harness: HarnessName;
  enabled: boolean;
  baseUrl?: string;
  defaultModel?: string;
  hasApiKey: boolean;
  keyPrefix?: string;
  source?: "vault" | "env" | "unconfigured";
  lastCheckedAt?: string;
  lastStatus?: "healthy" | "error" | "untested";
  lastError?: string;
  lastLatencyMs?: number;
  updatedAt: string;
}

export interface MCPServerSpec {
  id?: string;
  name: string;
  transport?: string;
  url: string;
  auth: {
    /** workspace-oauth and workspace-secret are for servers in the workspace's catalog. */
    type: "none" | "end-user-oauth" | "workspace-oauth" | "workspace-secret";
    provider?: string;
    scopes?: string[];
    secretRef?: string;
    /** Name the end user and their customer account in the headers of each call. Needs workspace-secret. */
    sendIdentity?: boolean;
  };
  allowedTools?: string[];
  blockedTools?: string[];
}

/** A function of the app the agent is embedded in. */
export interface AppActionSpec {
  name: string;
  description: string;
  inputSchema?: Record<string, unknown>;
  timeoutSec?: number;
}

export type HarnessName = "claude-agent-sdk" | "openai-agents-sdk" | "pi" | "google-adk" | "antigravity-sdk" | "demo";

/** One harness as the control plane offers it (GET /v1/models). */
export interface HarnessCatalogEntry {
  harness: HarnessName;
  label: string;
  provider?: ModelProviderID;
  providerName?: string;
  models: string[];
  defaultModel: string;
  /** A run can start now: the provider has a key or local endpoint, or none is needed. */
  ready: boolean;
  /** Never needs a key (the demo harness). */
  keyless?: boolean;
}

export interface HarnessBinding {
  harness: HarnessName;
  model: string;
  providerBaseUrl?: string;
}

export interface AgentSpec {
  apiVersion?: string;
  kind?: string;
  metadata: {
    id?: string;
    name: string;
    version?: number;
    description?: string;
    labels?: Record<string, string>;
  };
  instructions: {
    system: string;
    skills?: Array<{ name: string; content?: string; description?: string; source?: string }>;
  };
  runtime: {
    harness: HarnessName;
    model: string;
    providerBaseUrl?: string;
    clusterId?: string;
    /** A run can take hours, and takes messages while it works (claude-agent-sdk only). */
    longRunning?: boolean;
    /** The id or the name of the workspace's sandbox environment that the agent works in. */
    sandboxEnvironment?: string;
    /** Git repositories that are checked out in the agent's workspace. */
    repositories?: GitRepository[];
    fallback?: HarnessBinding;
    harnessOverrides?: Record<string, Record<string, unknown>>;
  };
  tools: {
    mcpServers?: MCPServerSpec[];
    appActions?: AppActionSpec[];
    builtIn: {
      memory: boolean;
      workspace: {
        enabled: boolean;
        persistence?: string;
        bash?: boolean;
      };
      delegateAgents?: string[];
      /** Ids of the collections of documents that the agent can search. */
      knowledge?: string[];
      webFetch?: { enabled: boolean; allowedHosts?: string[] };
    };
  };
  policies: {
    approvals: {
      requireApprovalFor?: string[];
      /** Who may answer approvals. "staff": only the workspace's team, not the agent's own user. */
      approvers?: "anyone" | "staff";
    };
    budgets?: {
      maxTurnsPerRun?: number;
      sandboxTimeoutSec?: number;
    };
    toolRules?: ToolPolicyRule[];
    /** Commands that show whether the agent did a task of a piece of work right. */
    checks?: { name: string; command: string; path?: string; timeoutSec?: number }[];
    allowedTools?: string[];
    blockedTools?: string[];
    defaultAction?: ToolPolicyAction;
  };
  channels?: {
    web?: boolean;
    slack?: boolean;
    teams?: boolean;
  };
}

export interface VersionMeta {
  author?: string;
  note?: string;
  createdAt: string;
}

export interface Deployment {
  environment: string;
  version: number;
  fromVersion: number;
  actor?: string;
  note?: string;
  at: string;
}

export interface AgentRecord {
  id: string;
  latestVersion: number;
  environments: Record<string, number>;
  versions: Record<string, AgentSpec>;
  versionMeta?: Record<string, VersionMeta>;
  deployments?: Deployment[];
  owner?: string;
  archived?: boolean;
  createdAt: string;
  updatedAt: string;
}

export interface CanonicalMessage {
  role: "user" | "assistant" | "tool" | "system";
  content: string;
  harness?: string;
  model?: string;
}

export interface ThreadRecord {
  id: string;
  agentId: string;
  endUserId: string;
  /** The customer account the end user belongs to, if any. */
  accountId?: string;
  lastHarness?: string;
  lastModel?: string;
  messages?: CanonicalMessage[] | null;
  /** List views only. */
  channel?: "web" | "slack" | "teams";
  messageCount?: number;
  lastMessage?: string;
  createdAt: string;
  updatedAt: string;
}

export interface RunRecord {
  id: string;
  threadId: string;
  agentId: string;
  version?: number;
  /** The environment the run was started in, if the caller named one. */
  environment?: "dev" | "prod";
  endUserId?: string;
  accountId?: string;
  /** The piece of work that the run is for, and its step there. */
  workId?: string;
  workStep?: string;
  /** An agent of the work asked this one for help. */
  workHelper?: boolean;
  /** The collections of documents that the run can search. */
  knowledge?: string[];
  /** Those it works in. Only for runs that can search documents. */
  repositories?: string[];
  harness: string;
  model: string;
  clusterId?: string;
  prompt?: string;
  /** The run takes messages while it works. */
  longRunning?: boolean;
  status: "running" | "completed" | "failed" | "cancelled";
  finalText?: string;
  error?: string;
  inputTokens: number;
  outputTokens: number;
  costUsd: number;
  durationMs: number;
  createdAt: string;
  updatedAt: string;
}

export type Role = "admin" | "developer" | "viewer" | "metering";

export interface Principal {
  tenantId: string;
  subject: string;
  role: Role;
}

export interface Workspace {
  id: string;
  orgId?: string;
  name: string;
  defaultHarness: string;
  defaultModel: string;
  /** Where Studio points new agents: "local" (built in) or a cluster id. Absent until someone chooses. */
  defaultClusterId?: string;
  /** Read-only: an admin has saved the name at least once. */
  nameConfirmed?: boolean;
  retentionDays: number;
  /** Runs one end user may start; 0 or absent means no limit. Counted per control-plane replica. */
  endUserLimits?: { runsPerMinute: number; runsPerDay: number };
  /** New runs stop once this month's estimated spend reaches it. Send 0 to remove. */
  monthlyBudgetUsd?: number;
  /** For each customer account that has no limits of its own. Send 0 for no limit. */
  accountLimits?: AccountLimits;
}

/** What the users of one customer account can use together. An absent field inherits; 0 is no limit. */
export interface AccountLimits {
  runsPerMinute?: number;
  runsPerDay?: number;
  monthlyBudgetUsd?: number;
}

/** A customer of the workspace, whose end users belong together. */
export interface CustomerAccount {
  /** The workspace's own id for its customer. */
  id: string;
  name?: string;
  /** Its own limits; effectiveLimits has the workspace's filled in. */
  limits?: AccountLimits;
  effectiveLimits: AccountLimits;
  /** Since monthStart. */
  usage: { runs: number; inputTokens: number; outputTokens: number; estimatedCostUsd: number };
  monthStart: string;
  createdAt: string;
}

export interface EvalCase {
  name?: string;
  input: string;
  expect?: { contains?: string[]; notContains?: string[]; regex?: string; maxLatencyMs?: number };
}

export interface EvalTarget {
  label?: string;
  version?: number;
  environment?: "dev" | "prod";
  harness?: string;
  model?: string;
}

export interface EvalSummary {
  target: number;
  label: string;
  harness: string;
  model: string;
  version: number;
  passed: number;
  failed: number;
  errors: number;
  passRate: number;
  avgLatencyMs: number;
  p95LatencyMs: number;
  inputTokens: number;
  outputTokens: number;
  costUsd: number;
}

export interface EvalRecord {
  id: string;
  agentId: string;
  tenantId: string;
  name?: string;
  status: "running" | "completed" | "failed";
  error?: string;
  cases?: EvalCase[];
  targets: EvalTarget[];
  results?: Array<{
    target: number;
    case: number;
    runId?: string;
    status: "passed" | "failed" | "error";
    failures?: string[];
    output?: string;
    latencyMs: number;
    inputTokens: number;
    outputTokens: number;
    costUsd: number;
  }>;
  summary: EvalSummary[];
  createdAt: string;
  completedAt?: string;
}

export type WebhookEventType = "run.completed" | "run.failed" | "run.cancelled" | "approval.required" | "approval.resolved" | "member.signed_up" | "member.invited" | "*";

export interface Webhook {
  id: string;
  tenantId: string;
  url: string;
  events: WebhookEventType[];
  description?: string;
  enabled: boolean;
  createdBy?: string;
  createdAt: string;
}

/** What an admin sets for the machine that agents work in. */
export interface SandboxEnvironmentInput {
  name: string;
  description?: string;
  /** A container image based on glibc. Empty means yaaf's own. */
  image?: string;
  packages?: { npm?: string[]; pip?: string[] };
  /** Runs once, after the packages. Runs get what it puts in /env. */
  setupScript?: string;
  resources?: { cpu?: number; memoryMb?: number; diskGb?: number };
  network?: {
    access?: "limited" | "open";
    /** Such as api.example.com, *.example.com or db.example.com:5432. */
    allowedHosts?: string[];
    packageRegistries?: boolean;
  };
}

export interface SandboxEnvironment extends SandboxEnvironmentInput {
  id: string;
  tenantId: string;
  network: NonNullable<SandboxEnvironmentInput["network"]>;
  /** How often its setup was asked to run again. */
  revision?: number;
  createdBy?: string;
  createdAt: string;
  updatedAt: string;
  /** The agents that use it. */
  agents: { id: string; name: string }[];
}

/** A Git repository that an agent works in. */
export interface GitRepository {
  /** Such as https://github.com/acme/shop. */
  url: string;
  branch?: string;
  /** How many commits of history to fetch. 0 means all. */
  depth?: number;
  /** The folder in the workspace. The repository's name if unset. */
  path?: string;
  /** Branches that the agent may push, within what the workspace's Git access allows. All of those if unset, none if empty. */
  push?: string[];
  readOnly?: boolean;
}

/** A credential for repositories at a Git host. It can't be read back. */
export interface GitAccessInput {
  kind: "github_app" | "token";
  /** Such as github.com/acme/shop, or github.com/acme/* for all that begin so. */
  repositories: string[];
  /** Branches that agents may push. yaaf/* if unset, none if empty. */
  push?: string[];
  /** Gives agents GitHub's tools for pull requests. */
  pullRequests?: boolean;
  /** A GitHub App's ID or client ID. */
  appId?: string;
  /** The app's .pem file. Leave it out to keep the saved one. */
  privateKey?: string;
  username?: string;
  /** Leave it out to keep the saved one. */
  token?: string;
}

export interface GitAccess {
  id: string;
  kind: "github_app" | "token";
  repositories: string[];
  push: string[];
  pullRequests: boolean;
  appId?: string;
  username?: string;
  tenantId: string;
  createdBy?: string;
  createdAt: string;
  updatedAt: string;
}

/** Whether a GitHub App sends its events to the server. */
export interface GitHubAppEvents {
  on: boolean;
  url?: string;
  /** Where the app sends them instead. */
  otherUrl?: string;
  app: string;
  appUrl?: string;
  /** The events that are ticked in the app's settings on GitHub. */
  events: string[];
}

/** Where a workspace sends its runs' traces. Header values can't be read back. */
export interface TraceExport {
  /** The full URL traces are posted to, ending in /v1/traces. */
  endpoint: string;
  headerNames: string[];
  enabled: boolean;
  /** Leaves end-user ids and error messages out of the traces. */
  redact: boolean;
  updatedAt: string;
  updatedBy?: string;
  /** How the latest delivery went. */
  lastAttempt?: { ok: boolean; error?: string; at: string };
  /** When a trace was last dropped because too many were waiting for the endpoint. */
  droppedAt?: string;
}

export interface SSOSummary {
  enabled: boolean;
  protocol: "oidc" | "saml";
  displayName?: string;
  enforceSso: boolean;
  openSignup?: boolean;
  /** Some organization signs its people in with its own identity provider: see ssoStartUrl's email. */
  orgSso?: boolean;
}

export interface SSOConfig extends SSOSummary {
  issuer?: string;
  clientId?: string;
  clientSecret?: string;
  clientSecretSet?: boolean;
  redirectUrl?: string;
  samlMetadataUrl?: string;
  /** IdP metadata XML pasted in, used instead of samlMetadataUrl. */
  samlMetadataXml?: string;
  /** Read-only: what to register in the IdP for SAML. */
  samlServiceProvider?: { entityId: string; acsUrl: string; metadataUrl: string };
  /** Read-only: the OIDC redirect URI the server will use. */
  oidcRedirectUrl?: string;
  allowedDomains: string[];
  defaultRole: Role;
  /** Admits identity providers that don't say whether an email address is verified. */
  allowUnverifiedEmail?: boolean;
  /** Read-only: a SCIM token exists. */
  scimEnabled?: boolean;
}

/** An email domain that an organization owns, or has yet to prove it owns. */
export interface OrgDomain {
  domain: string;
  verified: boolean;
  verifiedAt?: string | null;
  /** The DNS TXT record that proves it. */
  recordName: string;
  recordValue: string;
}

/** The single sign-on an organization set up for its own people. */
export interface OrgSSOConfig extends Omit<SSOConfig, "allowedDomains" | "openSignup" | "redirectUrl" | "orgSso"> {
  /** Read-only: change them with addOrgDomain, verifyOrgDomain and removeOrgDomain. */
  domains: OrgDomain[];
  /** Read-only: opens the identity provider right away. */
  signInUrl: string;
}

export interface Me {
  principal: Principal;
  name: string;
  email: string;
  authMethod: "local" | "session" | "api-key";
  /** True when the caller belongs to the operator ("default") workspace. */
  isOperator?: boolean;
  /** True when the caller administers the active workspace's organization, and may add workspaces to it. */
  isOrgAdmin?: boolean;
  /** Workspaces the caller has been invited to and hasn't answered yet. */
  invitations?: Invitation[];
  /** Organization ID of the active workspace, when assigned. */
  orgId?: string;
  workspace: Workspace;
  sso: SSOSummary;
  /** Deployment label from YAAF_ENVIRONMENT, e.g. "production". */
  environment?: string;
  /** Name of the operator's account page, when there is one and the caller may open it for the active organization. */
  accountPage?: string;
  /** The active workspace's organization. Null for the operator's own. */
  organization?: MyOrganization | null;
}

export interface MyOrganization {
  name: string;
  /** True until someone replaces the name that signup gave it. */
  namePending: boolean;
  /** Set by the operator, for people who may open its account page. */
  account?: AccountStatus;
}

export interface AccountStatus {
  status: string;
  /** When the status ends, if it does. */
  until?: string;
}

/** A pending invitation, as the invited person sees it. */
export interface Invitation {
  id: string;
  workspaceId: string;
  workspaceName: string;
  orgName?: string;
  role: Role;
  invitedBy?: string;
  createdAt: string;
}

export interface Member {
  id: string;
  tenantId: string;
  email: string;
  name?: string;
  role: Role;
  status: "active" | "invited" | "suspended";
  source: "sso" | "invite" | "signup" | "scim";
  invitedBy?: string;
  createdAt: string;
  lastActiveAt?: string;
}

/** What a person lets an app do for them. */
export type AppPermission = "read" | "build" | "publish";

/** An AI app someone connected to a workspace over MCP. */
export interface ConnectedApp {
  id: string;
  tenantId: string;
  /** URL of the app's client metadata document. Its host is verified; `name` is what the app calls itself. */
  clientId: string;
  name: string;
  redirectUri: string;
  permissions: AppPermission[];
  email: string;
  createdAt: string;
  lastUsedAt: string;
  expiresAt: string;
}

/** An app waiting for the signed-in person to allow or refuse it. */
export interface AppConnectionRequest {
  name: string;
  clientHost: string;
  redirectHost: string;
  /** The app runs on the person's own computer. */
  local: boolean;
  permissions: AppPermission[];
  email: string;
  workspaces: { id: string; name: string; role: Role }[];
}

export interface APIKeyRecord {
  id: string;
  tenantId: string;
  name: string;
  prefix: string;
  role: Role;
  createdBy: string;
  createdAt: string;
  lastUsedAt?: string;
}

export interface UsagePoint {
  bucket: string;
  key: string;
  runs: number;
  inputTokens: number;
  outputTokens: number;
  estimatedCostUsd: number;
}

export interface ChannelStatus {
  channel: "web" | "slack" | "teams";
  configured: boolean;
  /** Path the platform sends this workspace's events to, without its last segment ("/events", "/messages"). */
  webhookPath?: string;
  defaultAgentId?: string;
  appId?: string;
  /** Teams: the Microsoft Entra directory of a single-tenant bot. */
  tenantId?: string;
  apiBaseUrl?: string;
  socketMode?: boolean;
  /** Slack: the id of the channel that hears about tool calls waiting for a person. */
  approvalsChannel?: string;
  requireRs256?: boolean;
  openIdMetadataUrl?: string;
  threads: number;
  /** Slack channel or Teams channel/team ids linked to a specific agent. */
  routes?: ChannelRoute[];
}

export interface ChannelRoute {
  /** Slack channel id (C0123…) or Teams channel / team / conversation id. */
  match: string;
  agentId: string;
  /** Optional display name, e.g. "#support". */
  label?: string;
}

/** A tool call that waits for a person's approval. */
export interface WaitingApproval {
  runId: string;
  callId: string;
  threadId: string;
  agentId: string;
  agentName?: string;
  endUserId?: string;
  accountId?: string;
  /** The piece of work that the run is for. */
  workId?: string;
  toolName: string;
  args?: Record<string, unknown>;
  /** The tool rule's reason for asking. */
  reason?: string;
  requestedAt: string;
}

export interface Page<T> {
  items: T[];
  total: number;
}

/** Raised for non-2xx responses; carries the HTTP status. */
export class YaafApiError extends Error {
  constructor(
    message: string,
    public readonly status: number,
    public readonly body?: unknown,
  ) {
    super(message);
    this.name = "YaafApiError";
  }
}

export interface CanonicalEvent {
  id: string;
  seq: number;
  runId: string;
  threadId: string;
  agentId?: string;
  harness?: string;
  model?: string;
  type: string;
  timestamp: string;
  payload?: Record<string, unknown>;
}

export interface MemoryEntry {
  id: string;
  scope: string;
  key: string;
  value: string;
  updatedAt: string;
}

export interface HealthInfo {
  status: string;
  driver: string;
  clusters?: number;
}

export type ClusterTarget =
  | "gke-gvisor"
  | "kubernetes"
  | "docker"
  | "bedrock-agentcore"
  | "vertex-agent-engine"
  | "azure-foundry";

export interface ClusterInfo {
  id: string;
  tenantId?: string;
  name: string;
  region: string;
  driver: string;
  provider?: string;
  mode: "embedded" | "byoc" | "managed-cloud";
  harnesses: string[];
  /** Model providers this cluster has keys for. Absent when the cluster doesn't report them. */
  providers?: string[];
  /** The yaaf version a connected agent plane reports. */
  version?: string;
  /** The control plane's version, when a connected agent plane runs another one. */
  upgradeTo?: string;
  status: "online" | "offline" | "provisioning" | "draining" | "error";
  draining?: boolean;
  namespace?: string;
  endpoint?: string;
  /** The engine behind a Vertex AI Agent Engine cluster. */
  engine?: string;
  /** yaaf created that engine, so removing the cluster deletes it. */
  ownsEngine?: boolean;
  deploymentId?: string;
  labels?: Record<string, string>;
  connectedAt: string;
  lastSeenAt: string;
}

export interface DeployClusterRequest {
  clusterId?: string;
  name: string;
  target: ClusterTarget;
  mode: "guided" | "control-plane";
  region: string;
  namespace?: string;
  controlPlaneUrl?: string;
  imageTag?: string;
  harnesses?: string[];
  dryRun?: boolean;
  kubeconfig?: string;
  kubeContext?: string;
  runtimeClass?: string;
  endpoint?: string;
  projectId?: string;
  accountId?: string;
  subscriptionId?: string;
  resourceGroup?: string;
  credentials?: string;
  /** Vertex AI Agent Engine: create an engine from this workers image in Artifact Registry. */
  engineImage?: string;
  /** The service account agents on that new engine run as. */
  serviceAccount?: string;
  /** Vertex AI Agent Engine: use this engine, by resource name or ID, instead of creating one. */
  engine?: string;
}

/** What an admin needs to know about the control plane to prepare Google Cloud for it. */
export interface VertexSetup {
  /** The control plane's own service account. Absent when it can't be detected. */
  serviceAccount?: string;
  projectId?: string;
  /** Where agents on Agent Engine call back to. */
  callbackUrl?: string;
  callbackUrlReachable: boolean;
}

export interface DeploymentJob {
  id: string;
  tenantId?: string;
  clusterId: string;
  clusterName: string;
  target: string;
  mode: "guided" | "control-plane";
  region: string;
  namespace?: string;
  driver: string;
  dryRun?: boolean;
  status: "pending" | "running" | "succeeded" | "failed";
  logs: string[];
  commands?: Record<string, string>;
  error?: string;
  createdBy?: string;
  createdAt: string;
  updatedAt: string;
  completedAt?: string;
}

export interface DeployClusterResult {
  cluster: ClusterInfo;
  deployment: DeploymentJob;
  joinToken?: string;
}

export interface OAuthProviderSummary {
  name: string;
  clientId: string;
  authUrl: string;
  tokenUrl: string;
  scopes?: string[];
  /** How the app signs in at `tokenUrl`: `basic` for an HTTP Basic header, otherwise in the request body. */
  tokenAuth?: "basic";
  /** An app of the server's home workspace that every workspace may use. */
  shared?: boolean;
}

/** The workspace's own account at an OAuth provider, which an admin connects for all its agents. */
export interface WorkspaceConnection {
  provider: string;
  connected: boolean;
  connectedAt?: string;
  scopes?: string[];
  /**
   * The OAuth app was deleted. An account from an app shared with every workspace stays in
   * use until its token runs out or an admin disconnects it. One from the workspace's own
   * app stops working at the next call.
   */
  providerRemoved?: boolean;
}

export interface OAuthProviderTemplate {
  name: string;
  displayName: string;
  category: string;
  authUrl: string;
  tokenUrl: string;
  defaultScopes: string[];
  docsUrl: string;
  notes?: string;
  tokenAuth?: "basic";
}

/** A tool server yaaf knows the address and sign-in of. */
/** A whole setup in one document: agents, the tool servers they use, schedules, triggers and evals. */
export interface Bundle {
  name: string;
  version: string;
  title?: string;
  description?: string;
  questions?: { key: string; prompt: string; default?: string; required?: boolean }[];
  toolServers?: { name: string; gallery?: string; url?: string; auth?: Record<string, unknown>; description?: string }[];
  agents: { name: string; spec: Record<string, unknown>; toolServers?: string[]; delegates?: string[] }[];
  schedules?: { name: string; agent: string; cron: string; prompt: string; enabled?: boolean }[];
  /**
   * Start an agent on a signed webhook or on events of a GitHub App. In `prompt`, `{{key}}`
   * is an answer if the bundle asks that question, and a field of the event otherwise.
   */
  triggers?: {
    name: string;
    agent: string;
    source?: "webhook" | "github";
    github?: { gitAccessId: string; events: string[]; repositories?: string[]; checkout?: boolean; bots?: boolean };
    prompt: string;
    conditions?: { field: string; values: string[] }[];
    /** Start a piece of work for each event instead of a single run. */
    work?: { about?: string; title?: string; limits?: Record<string, number> };
    /** For a new trigger, dev if left out. An existing trigger keeps its environment unless this names one. */
    environment?: string;
    runsPerDay?: number;
    enabled?: boolean;
  }[];
  evals?: { name: string; agent: string; cases: Record<string, unknown>[] }[];
}

export interface BundleStep {
  /** `access` lets an agent use a tool server; `evals` are the eval cases kept with the bundle. */
  kind: "toolServer" | "agent" | "schedule" | "trigger" | "access" | "evals";
  name: string;
  action: "create" | "update" | "unchanged" | "delete";
  id?: string;
  /** The fields an update changes, such as instructions.system. */
  changes?: string[];
  detail?: string;
  /**
   * What to show a person before they agree to a step that creates or updates something.
   * It comes from the bundle as the server applies it, with answers and defaults filled in.
   */
  facts?: BundleStepFacts;
}

export interface BundleStepFacts {
  /** A tool server's address, and its sign-in. `secretRef` names the workspace secret sent to the address. */
  url?: string;
  authType?: string;
  provider?: string;
  secretRef?: string;
  /** Each call also carries the end user's id and account id. */
  sendIdentity?: boolean;
  /** A schedule's time, in UTC. `enabled` is there for a new schedule or trigger only. */
  cron?: string;
  enabled?: boolean;
  /** What starts a trigger's runs, and for GitHub which events and repositories count. */
  source?: string;
  events?: string[];
  repositories?: string[];
  /** The agent works in the event's repository. */
  checkout?: boolean;
  /** The most runs a trigger starts in a day. */
  runsPerDay?: number;
  /** An event starts a piece of work instead of a single run. */
  work?: boolean;
  /** The agent's environment a trigger's runs use. Left out when an existing trigger keeps its own. */
  environment?: string;
  /** Events that other apps caused count too. */
  bots?: boolean;
  /** An agent's action for a tool call that no rule matches. */
  defaultAction?: string;
  /** The patterns of the agent's rules that let tools run without approval. */
  allowRules?: string[];
  /** Tool servers written into the agent's own spec. */
  ownToolServers?: (Pick<BundleStepFacts, "url" | "authType" | "provider" | "secretRef" | "sendIdentity"> & { name?: string })[];
}

export interface BundleApplyResult {
  name: string;
  version: string;
  /** False for a dry run. */
  applied: boolean;
  /** The version the workspace had applied before. */
  previous?: string;
  /** The last apply of this bundle stopped halfway; this one goes on from what it made. */
  incomplete?: boolean;
  /** The version the apply that stopped was writing. */
  attempted?: string;
  steps: BundleStep[];
  /** What the workspace still has to set up before the agents can use a tool server. */
  needs?: { kind: "oauthApp" | "account" | "secret"; name: string; toolServer: string }[];
}

export interface AppliedBundle {
  name: string;
  version: string;
  title?: string;
  answers?: Record<string, string>;
  agents: Record<string, { id: string; version: number }>;
  schedules: Record<string, string>;
  triggers?: Record<string, string>;
  /**
   * The last apply stopped halfway. `version` is then the last one that finished, or
   * empty if none has, and `attempted` is the version that apply was writing.
   */
  incomplete?: boolean;
  attempted?: string;
  appliedBy?: string;
  appliedAt: string;
  createdAt: string;
}

export interface MCPGalleryEntry {
  key: string;
  /** The name the server gets in the catalog. */
  name: string;
  displayName: string;
  description: string;
  category: string;
  url: string;
  auth: MCPServerSpec["auth"];
  docsUrl: string;
  notes?: string;
}

export interface ArtifactInfo {
  name: string;
  sizeBytes: number;
  contentType: string;
  source: string;
  updatedAt: string;
}

export interface AgentSchedule {
  id: string;
  tenantId: string;
  agentId: string;
  name: string;
  cronExpr: string;
  prompt: string;
  endUserId?: string;
  environment?: string;
  webhookUrl?: string;
  enabled: boolean;
  lastRunAt?: string;
  nextRunAt: string;
  lastJobId?: string;
  createdAt: string;
}

/** Which events of a GitHub App start an agent. */
export interface GitHubTrigger {
  /** Git access with a GitHub App. Only events from its repositories count. */
  gitAccessId: string;
  /** Such as `issues.labeled`, or `issues` for all of its actions. */
  events: string[];
  repositories?: string[];
  /** The agent works in the event's repository, in place of its own ones. */
  checkout?: boolean;
  /** Events that other apps caused count too. */
  bots?: boolean;
}

/** What starts an agent when another service sends a signed event. */
export interface AgentTrigger {
  id: string;
  tenantId: string;
  agentId: string;
  name: string;
  environment: string;
  /** What the agent is told. `{{issue.title}}` stands for a field of the event. */
  prompt: string;
  /** The event must meet each of them. */
  conditions?: TriggerCondition[];
  endUserId: string;
  accountId?: string;
  runsPerDay: number;
  enabled: boolean;
  source: "webhook" | "github";
  github?: GitHubTrigger;
  /** Set if events start pieces of work instead of single runs. */
  work?: WorkTrigger;
  /** Where a webhook's events go on the server, and the whole address if the server knows its own. */
  path?: string;
  url?: string;
  /** Only in the answer that made it. */
  secret?: string;
  lastDelivery?: TriggerDelivery;
  createdBy?: string;
  createdAt: string;
  updatedAt: string;
}

export interface TriggerCondition {
  field: string;
  values: string[];
}

export interface TriggerDelivery {
  at: string;
  status: "started" | "duplicate" | "ignored" | "refused";
  reason?: string;
  jobId?: string;
}

export interface AgentTriggerInput {
  agentId: string;
  name: string;
  prompt: string;
  /** `webhook` if unset. */
  source?: "webhook" | "github";
  github?: GitHubTrigger;
  work?: WorkTrigger;
  environment?: string;
  conditions?: TriggerCondition[];
  endUserId?: string;
  accountId?: string;
  runsPerDay?: number;
  enabled?: boolean;
}

/** Later events about the same thing go to the same piece of work. */
export interface WorkTrigger {
  /** The field of the event that tells things apart, such as `issue.html_url`, which is also the default for GitHub. */
  about?: string;
  /** The field with the title. */
  title?: string;
  limits?: Partial<WorkLimits>;
}

export type WorkStatus = "working" | "needs_you" | "ready" | "done" | "cancelled";

export interface WorkLimits {
  maxTasks: number;
  /** Tasks that go on at the same time. */
  maxParallel: number;
  /** No other run starts once the ended ones cost that much. Unset or 0 is no limit. */
  maxCostUsd?: number;
  /** How often an agent goes on because its checks failed, for each task. */
  maxRounds: number;
}

/** A piece of work: a lead agent, and the tasks it gave to other agents. */
export interface Work {
  id: string;
  /** The lead agent. */
  agentId: string;
  environment?: string;
  title: string;
  status: WorkStatus;
  /** Why the status is `needs_you`. */
  reason?: string;
  /** What the lead agent said last. */
  summary?: string;
  costUsd: number;
  limits: WorkLimits;
  endUserId: string;
  accountId?: string;
  createdBy?: string;
  /** The lead agent's thread. */
  threadId?: string;
  /** What events are about that go to this piece of work, such as an issue's address. */
  about?: string;
  triggerId?: string;
  /** What the lead agent was asked. Empty in a list. `event` is set if a trigger sent it. */
  messages: { id: string; text: string; by?: string; at: string; event?: string }[];
  tasks: WorkTask[];
  /** The runs, in the order in which they started. Empty in a list. */
  steps: WorkStep[];
  /** What all agents of the work have, in place of their own. */
  repositories?: GitRepository[];
  /** Those that agents of the work opened. `taskId` is unset for the lead agent's. */
  pullRequests: WorkPullRequest[];
  approvals?: WaitingApproval[];
  createdAt: string;
  updatedAt: string;
}

/** A group of documents that agents can search. */
export interface KnowledgeCollection {
  id: string;
  tenantId: string;
  name: string;
  /** What is in it. Agents see this. */
  description?: string;
  createdBy?: string;
  createdAt: string;
  updatedAt: string;
}

export interface KnowledgeSource {
  id: string;
  tenantId: string;
  collectionId: string;
  /** Where the documents come from: uploads, a Git repository or web pages. */
  kind: "files" | "git" | "pages";
  git?: KnowledgeGitOrigin;
  pages?: string[];
  /** For `git` and `pages`: how the documents are kept up to date. */
  sync?: KnowledgeSync;
  name: string;
  /** The only customer account whose runs see it. */
  accountId?: string;
  /** Only runs in such a repository see it, such as `github.com/acme/shop` or `github.com/acme/*`. */
  repository?: string;
  /** How many documents it has. */
  documents: number;
  createdAt: string;
  updatedAt: string;
}

export interface KnowledgeGitOrigin {
  url: string;
  /** By default the repository's main one. */
  branch?: string;
  /** Only files in this folder. */
  folder?: string;
  /** Patterns for file names, such as `*.md`. */
  files?: string[];
}

export interface KnowledgeSync {
  /** yaaf is reading it, or starts in a moment. */
  running: boolean;
  /** When yaaf last finished reading it. */
  at?: string;
  next?: string;
  commit?: string;
  branch?: string;
  /** Why the last try failed. The documents from before stay. */
  error?: string;
  /** How many files or pages couldn't be read, and why for a few of them. */
  skipped?: number;
  skippedWhy?: string[];
}

export interface KnowledgeSourceInput {
  name: string;
  kind?: KnowledgeSource["kind"];
  git?: KnowledgeGitOrigin;
  pages?: string[];
  accountId?: string;
  repository?: string;
}

export interface KnowledgeDocument {
  id: string;
  tenantId: string;
  sourceId: string;
  /** Unique in its source. */
  name: string;
  title: string;
  url?: string;
  /** Only when you get one document. */
  text?: string;
  bytes: number;
  updatedAt: string;
  /** The embeddings service failed, so a search finds the document only by its words. */
  wordsOnly?: boolean;
}

export interface KnowledgeHit {
  documentId: string;
  sourceId: string;
  name: string;
  title: string;
  url?: string;
  /** The document's title and the headings above the passage. */
  heading?: string;
  text: string;
}

export interface KnowledgeUsage {
  documents: number;
  maxDocuments: number;
  bytes: number;
  maxBytes: number;
}

export interface WorkPullRequest {
  url: string;
  repository: string;
  title?: string;
  taskId?: string;
  /** Stays open unless the GitHub App sends its events. */
  state: "open" | "merged" | "closed";
  /** How often its failed checks sent the agent back. */
  rounds?: number;
  /** The last commit whose checks failed. */
  failedAt?: string;
  /** Why the agent isn't sent back any more. */
  gaveUp?: string;
}

export interface WorkTask {
  id: string;
  agentId: string;
  title: string;
  /** Empty in a list, like `result`. */
  prompt: string;
  /** The branch that its agent can push. */
  branch?: string;
  status: "queued" | "running" | "completed" | "failed" | "cancelled";
  threadId?: string;
  result?: string;
  error?: string;
  createdAt: string;
  endedAt?: string;
}

export interface WorkStep {
  id: string;
  /** Unset for the lead agent. */
  taskId?: string;
  runId?: string;
  status: "running" | "completed" | "failed" | "cancelled";
  error?: string;
  /** Runs before it whose checks failed. */
  round?: number;
  checks?: { name: string; passed: boolean; output?: string; durationMs?: number }[];
  costUsd: number;
  createdAt: string;
  endedAt?: string;
}

export interface WorkInput {
  agentId: string;
  prompt: string;
  title?: string;
  environment?: string;
  endUserId?: string;
  accountId?: string;
  repositories?: GitRepository[];
  limits?: Partial<WorkLimits>;
}

export interface BackgroundJob {
  id: string;
  tenantId?: string;
  agentId: string;
  threadId: string;
  endUserId: string;
  prompt: string;
  environment?: string;
  webhookUrl?: string;
  scheduleId?: string;
  triggerId?: string;
  repository?: string;
  workId?: string;
  workStep?: string;
  status: "queued" | "running" | "completed" | "dead_letter";
  attempts: number;
  maxAttempts: number;
  runAfter: string;
  lastError?: string;
  createdAt: string;
  updatedAt: string;
}

export interface UserConnectionSummary {
  endUserId: string;
  provider: string;
  scopes?: string[];
  connectedAt: string;
}

export interface AuditEntry {
  id: string;
  timestamp: string;
  tenantId: string;
  actor: string;
  role: string;
  action: string;
  resourceId: string;
  details?: Record<string, unknown>;
}

export interface UsageBreakdown {
  runs: number;
  inputTokens: number;
  outputTokens: number;
  estimatedCostUsd: number;
}

export interface MeteringSummary {
  totalRuns: number;
  totalInputTokens: number;
  totalOutputTokens: number;
  totalCostUsd: number;
  byHarness: Record<string, UsageBreakdown>;
  byAgent?: Record<string, UsageBreakdown>;
  byModel?: Record<string, UsageBreakdown>;
  byCluster?: Record<string, UsageBreakdown>;
}

/**
 * "closed" means the stream ended for good, usually because the end-user
 * token expired or was rejected: pass a fresh token to reconnect.
 */
export type ConnectionState = "connecting" | "open" | "reconnecting" | "closed";

export interface AuthMe {
  tenantId: string;
  subject: string;
  role: string;
  authEnforced: boolean;
}

const sourcePath = (collection: string, source: string) => `/v1/knowledge/${encodeURIComponent(collection)}/sources/${encodeURIComponent(source)}`;

export class YaafClient {
  constructor(
    public readonly baseUrl: string,
    /**
     * Optional credential. An end-user JWT (from POST /v1/auth/end-user-token) is
     * sent as `Authorization: Bearer`; an API key (servers, CI) as X-Yaaf-API-Key.
     * Neither is ever put in a URL.
     */
    public readonly apiKey?: string,
    /** Send cookies (Studio SSO sessions) on cross-origin requests. */
    private readonly credentials: RequestCredentials = "same-origin",
  ) {}

  private workspace?: string;

  /**
   * Scope later requests to a workspace (sent as X-Yaaf-Workspace). Operators can pick
   * any tenant; other principals can only pick their own. Pass undefined to clear.
   */
  setWorkspace(id: string | undefined): void {
    this.workspace = id || undefined;
  }

  /** The workspace set with setWorkspace, if any. */
  selectedWorkspace(): string | undefined {
    return this.workspace;
  }

  private url(path: string): string {
    return `${this.baseUrl.replace(/\/$/, "")}${path}`;
  }

  private authHeaders(): Record<string, string> {
    if (!this.apiKey) return {};
    // JWTs have exactly two dots; yaaf API keys never do.
    if (isJwt(this.apiKey)) return { Authorization: `Bearer ${this.apiKey}` };
    return { "X-Yaaf-API-Key": this.apiKey };
  }

  private headers(extra?: Record<string, string>): Record<string, string> {
    return {
      ...this.authHeaders(),
      ...(this.workspace ? { "X-Yaaf-Workspace": this.workspace } : {}),
      ...(extra ?? {}),
    };
  }

  private async fetch(path: string, init?: RequestInit): Promise<Response> {
    return fetch(this.url(path), {
      credentials: this.credentials,
      ...init,
      headers: this.headers(init?.headers as Record<string, string> | undefined),
    });
  }

  private async json<T>(path: string, method = "GET", body?: unknown, headers?: Record<string, string>): Promise<T> {
    return this.check<T>(
      await this.fetch(path, {
        method,
        headers: body !== undefined ? { "Content-Type": "application/json", ...headers } : headers,
        body: body !== undefined ? JSON.stringify(body) : undefined,
      }),
    );
  }

  /** Legacy principal summary (tenant, subject, role). Prefer getMe(). */
  async getAuthMe(): Promise<AuthMe> {
    return this.json<AuthMe>("/v1/auth/me");
  }

  /** Told about every error response, before the call that got it fails. */
  onError?: (err: YaafApiError) => void;

  private async check<T>(res: Response): Promise<T> {
    if (!res.ok) {
      const txt = await res.text();
      let parsed: unknown;
      try {
        parsed = JSON.parse(txt);
      } catch {
        parsed = undefined;
      }
      const msg = (parsed as { error?: string } | undefined)?.error || txt || `HTTP ${res.status}`;
      const err = new YaafApiError(msg, res.status, parsed);
      this.onError?.(err);
      throw err;
    }
    if (res.status === 204) return undefined as T;
    return (await res.json()) as T;
  }

  async getHealth(): Promise<HealthInfo> {
    return this.json<HealthInfo>("/v1/healthz");
  }

  // ---------------------------------------------------------------- identity

  /** Current principal, workspace and auth method. Throws YaafApiError(401) when sign-in is required. */
  async getMe(): Promise<Me> {
    return this.json<Me>("/v1/me");
  }

  async logout(): Promise<void> {
    await this.json("/v1/auth/logout", "POST", {});
  }

  /**
   * URL that starts an SSO sign-in and returns the browser to `returnTo`. With an email address it
   * goes to the identity provider of the organization that owns the address's domain.
   */
  ssoStartUrl(returnTo = "/", email?: string): string {
    const q = new URLSearchParams({ returnTo });
    if (email) q.set("email", email);
    return this.url(`/v1/auth/sso/start?${q.toString()}`);
  }

  async getSSOConfig(): Promise<SSOConfig> {
    return this.json<SSOConfig>("/v1/auth/sso");
  }

  async updateSSOConfig(cfg: Partial<SSOConfig>): Promise<SSOConfig> {
    return this.json<SSOConfig>("/v1/auth/sso", "PUT", cfg);
  }

  async getOrgSSO(orgId: string): Promise<OrgSSOConfig> {
    return this.json<OrgSSOConfig>(this.orgSSOPath(orgId));
  }

  async updateOrgSSO(orgId: string, cfg: Partial<OrgSSOConfig>): Promise<OrgSSOConfig> {
    return this.json<OrgSSOConfig>(this.orgSSOPath(orgId), "PUT", cfg);
  }

  /** Returns the DNS record to create for the domain in `domains`. */
  async addOrgDomain(orgId: string, domain: string): Promise<OrgSSOConfig> {
    return this.json<OrgSSOConfig>(this.orgSSOPath(orgId, "/domains"), "POST", { domain });
  }

  async verifyOrgDomain(orgId: string, domain: string): Promise<OrgSSOConfig> {
    return this.json<OrgSSOConfig>(this.orgSSOPath(orgId, `/domains/${encodeURIComponent(domain)}/verify`), "POST", {});
  }

  async removeOrgDomain(orgId: string, domain: string): Promise<OrgSSOConfig> {
    return this.json<OrgSSOConfig>(this.orgSSOPath(orgId, `/domains/${encodeURIComponent(domain)}`), "DELETE");
  }

  /** Creates or replaces the organization's SCIM token. The token is returned only here. */
  async createOrgSCIMToken(orgId: string): Promise<{ token: string; baseUrl: string }> {
    return this.json(this.orgSSOPath(orgId, "/scim-token"), "POST", {});
  }

  async revokeOrgSCIMToken(orgId: string): Promise<void> {
    await this.json(this.orgSSOPath(orgId, "/scim-token"), "DELETE");
  }

  private orgSSOPath(orgId: string, rest = ""): string {
    return `/v1/organizations/${encodeURIComponent(orgId)}/sso${rest}`;
  }

  async getWorkspace(): Promise<Workspace> {
    return this.json<Workspace>("/v1/workspace");
  }

  async updateWorkspace(ws: Partial<Workspace>): Promise<Workspace> {
    return this.json<Workspace>("/v1/workspace", "PUT", ws);
  }

  async listWorkspaces(): Promise<Array<{ id: string; orgId?: string; name: string; role: Role; current: boolean }>> {
    const data = await this.json<{ workspaces: Array<{ id: string; orgId?: string; name: string; role: Role; current: boolean }> }>(
      "/v1/workspaces",
    );
    return data.workspaces ?? [];
  }

  async createWorkspace(ws: {
    name: string;
    id?: string;
    defaultHarness?: string;
    defaultModel?: string;
    retentionDays?: number;
  }): Promise<Workspace> {
    return this.json<Workspace>("/v1/workspaces", "POST", ws);
  }

  async deleteWorkspace(id: string): Promise<void> {
    await this.json(`/v1/workspaces/${encodeURIComponent(id)}`, "DELETE");
  }

  async listMembers(): Promise<Member[]> {
    const data = await this.json<{ members: Member[] }>("/v1/members");
    return data.members ?? [];
  }

  async inviteMember(email: string, role: Role, name = ""): Promise<Member> {
    return this.json<Member>("/v1/members", "POST", { email, role, name });
  }

  async updateMemberRole(id: string, role: Role): Promise<Member> {
    return this.json<Member>(`/v1/members/${encodeURIComponent(id)}`, "PATCH", { role });
  }

  async removeMember(id: string): Promise<void> {
    await this.json(`/v1/members/${encodeURIComponent(id)}`, "DELETE");
  }

  async listInvitations(): Promise<Invitation[]> {
    const data = await this.json<{ invitations: Invitation[] }>("/v1/invitations");
    return data.invitations ?? [];
  }

  /** The invitations to choose from at a first sign-in, before there is a session. */
  async getJoining(): Promise<{ email: string; invitations: Invitation[] }> {
    return this.json("/v1/auth/join");
  }

  /** Joins by invitation id, or starts an organization of one's own without one. Signs the browser in. */
  async join(invitationId?: string): Promise<{ returnTo: string }> {
    return this.json("/v1/auth/join", "POST", { invitationId: invitationId ?? "" });
  }

  async answerInvitation(id: string, answer: "accept" | "decline"): Promise<{ workspaceId: string; role: Role }> {
    return this.json(`/v1/invitations/${encodeURIComponent(id)}/${answer}`, "POST");
  }

  async listAPIKeys(): Promise<APIKeyRecord[]> {
    const data = await this.json<{ keys: APIKeyRecord[] }>("/v1/api-keys");
    return data.keys ?? [];
  }

  /** Returns the key record and its secret, which is shown only once. */
  async createAPIKey(name: string, role: Role): Promise<{ key: APIKeyRecord; secret: string }> {
    return this.json<{ key: APIKeyRecord; secret: string }>("/v1/api-keys", "POST", { name, role });
  }

  async revokeAPIKey(id: string): Promise<void> {
    await this.json(`/v1/api-keys/${encodeURIComponent(id)}`, "DELETE");
  }

  /** Apps connected to the workspace: everyone's for admins, otherwise the caller's own. */
  async listConnectedApps(): Promise<{ apps: ConnectedApp[]; mcpUrl: string }> {
    return this.json<{ apps: ConnectedApp[]; mcpUrl: string }>("/v1/connected-apps");
  }

  async disconnectApp(id: string): Promise<void> {
    await this.json(`/v1/connected-apps/${encodeURIComponent(id)}`, "DELETE");
  }

  async getAppConnectionRequest(request: string): Promise<AppConnectionRequest> {
    return this.json<AppConnectionRequest>(`/v1/connected-apps/request?request=${encodeURIComponent(request)}`);
  }

  /** Returns the address that takes the browser back to the app. */
  async answerAppConnectionRequest(
    request: string,
    answer: { approve: false } | { approve: true; workspaceId: string; permissions: AppPermission[] },
  ): Promise<{ redirectTo: string }> {
    return this.json<{ redirectTo: string }>("/v1/connected-apps/request", "POST", { request, ...answer });
  }

  // ---------------------------------------------------------------- fleet, usage, audit, channels

  async listClusters(): Promise<ClusterInfo[]> {
    const data = await this.json<{ clusters: ClusterInfo[] }>("/v1/fleet/clusters");
    return data.clusters ?? [];
  }

  async getMeteringSummary(): Promise<MeteringSummary> {
    return this.json<MeteringSummary>("/v1/metering/summary");
  }

  async getUsageTimeseries(opts: {
    groupBy?: "agent" | "harness" | "model" | "cluster" | "account";
    bucket?: "minute" | "hour" | "day";
    since?: string;
    agentId?: string;
    accountId?: string;
  } = {}): Promise<UsagePoint[]> {
    const q = new URLSearchParams();
    for (const [k, v] of Object.entries(opts)) if (v) q.set(k, String(v));
    const data = await this.json<{ points: UsagePoint[] }>(`/v1/metering/timeseries?${q.toString()}`);
    return data.points ?? [];
  }

  async listAudit(limit = 30): Promise<AuditEntry[]> {
    return (await this.queryAudit({ limit })).items;
  }

  async queryAudit(opts: {
    actor?: string;
    action?: string;
    resource?: string;
    since?: string;
    until?: string;
    limit?: number;
    offset?: number;
  } = {}): Promise<Page<AuditEntry>> {
    const q = new URLSearchParams();
    for (const [k, v] of Object.entries(opts)) if (v !== undefined && v !== "") q.set(k, String(v));
    const data = await this.json<{ entries: AuditEntry[]; total?: number }>(`/v1/audit?${q.toString()}`);
    return { items: data.entries ?? [], total: data.total ?? data.entries?.length ?? 0 };
  }

  /** URL that downloads the filtered audit log as CSV. */
  auditCsvUrl(opts: { actor?: string; action?: string; resource?: string; since?: string; until?: string } = {}): string {
    const q = new URLSearchParams({ format: "csv" });
    for (const [k, v] of Object.entries(opts)) if (v) q.set(k, String(v));
    return this.url(`/v1/audit?${q.toString()}`);
  }

  async listChannels(): Promise<ChannelStatus[]> {
    const data = await this.json<{ channels: ChannelStatus[] }>("/v1/channels");
    return data.channels ?? [];
  }

  /** Secrets may be left empty when editing a configured channel; the stored ones are kept. */
  async configureSlack(cfg: {
    signingSecret?: string;
    botToken?: string;
    appToken?: string;
    socketMode?: boolean;
    defaultAgentId: string;
    apiBaseUrl?: string;
    routes?: ChannelRoute[];
  }): Promise<void> {
    await this.json("/v1/channels/slack/config", "POST", cfg);
  }

  async configureTeams(cfg: {
    appId: string;
    appPassword?: string;
    tenantId?: string;
    openIdMetadataUrl?: string;
    requireRs256?: boolean;
    defaultAgentId: string;
    routes?: ChannelRoute[];
  }): Promise<void> {
    await this.json("/v1/channels/teams/config", "POST", cfg);
  }

  /** Disconnects the workspace's Slack or Teams app and deletes its credentials. */
  async disconnectChannel(channel: "slack" | "teams"): Promise<void> {
    await this.json(`/v1/channels/${encodeURIComponent(channel)}/config`, "DELETE");
  }

  /**
   * Choose the Slack channel that hears about tool calls waiting for a person, by its id
   * (such as C0123ABCD). An empty id turns the messages off.
   */
  async setSlackApprovalsChannel(channel: string): Promise<ChannelStatus> {
    return this.json<ChannelStatus>("/v1/channels/slack/approvals", "PUT", { channel });
  }

  /** Replace the agent links on a configured Slack or Teams channel. */
  async updateChannelRoutes(
    channel: "slack" | "teams",
    body: { defaultAgentId?: string; routes: ChannelRoute[] },
  ): Promise<ChannelStatus> {
    return this.json<ChannelStatus>(`/v1/channels/${encodeURIComponent(channel)}/routes`, "PUT", body);
  }

  // ---------------------------------------------------------------- agents

  async listAgents(opts: { includeArchived?: boolean } = {}): Promise<AgentRecord[]> {
    const data = await this.json<{ agents: AgentRecord[] }>(`/v1/agents${opts.includeArchived ? "?includeArchived=1" : ""}`);
    return data.agents ?? [];
  }

  async getAgent(id: string): Promise<AgentRecord> {
    return this.json<AgentRecord>(`/v1/agents/${encodeURIComponent(id)}`);
  }

  async createAgent(spec: AgentSpec): Promise<AgentRecord> {
    return this.json<AgentRecord>("/v1/agents", "POST", spec);
  }

  /** Publishes a new immutable version, with an optional release note. */
  async updateAgent(id: string, spec: AgentSpec, note = ""): Promise<AgentRecord> {
    const q = note ? `?note=${encodeURIComponent(note)}` : "";
    return this.json<AgentRecord>(`/v1/agents/${encodeURIComponent(id)}${q}`, "PUT", spec);
  }

  /** Points an environment at a version. `warnings` names agents that this one can't call in prod. */
  async promoteAgent(id: string, environment: string, version: number, note = ""): Promise<AgentRecord & { warnings?: string[] }> {
    return this.json<AgentRecord & { warnings?: string[] }>(`/v1/agents/${encodeURIComponent(id)}/promote`, "POST", { environment, version, note });
  }

  async setAgentArchived(id: string, archived: boolean): Promise<AgentRecord> {
    return this.json<AgentRecord>(`/v1/agents/${encodeURIComponent(id)}/archive`, "POST", { archived });
  }

  async deleteAgent(id: string): Promise<void> {
    await this.json(`/v1/agents/${encodeURIComponent(id)}`, "DELETE");
  }

  // ---------------------------------------------------------------- customer accounts

  /** The workspace's customer accounts with this month's usage, those that spent most first. */
  async listAccounts(opts: { q?: string; limit?: number; offset?: number } = {}): Promise<Page<CustomerAccount>> {
    const q = new URLSearchParams();
    for (const [k, v] of Object.entries(opts)) if (v !== undefined && v !== "") q.set(k, String(v));
    const data = await this.json<{ accounts: CustomerAccount[]; total: number }>(`/v1/accounts?${q.toString()}`);
    return { items: data.accounts ?? [], total: data.total ?? 0 };
  }

  async getAccount(id: string): Promise<CustomerAccount> {
    return this.json<CustomerAccount>(`/v1/accounts/${encodeURIComponent(id)}`);
  }

  /** Creates the account if there is none. `limits` replaces all of its own limits. */
  async updateAccount(id: string, patch: { name?: string; limits?: AccountLimits }): Promise<CustomerAccount> {
    return this.json<CustomerAccount>(`/v1/accounts/${encodeURIComponent(id)}`, "PUT", patch);
  }

  /** Deletes the account and the data of all its users. */
  async deleteAccount(id: string): Promise<{ threads: number }> {
    return this.json<{ threads: number }>(`/v1/accounts/${encodeURIComponent(id)}`, "DELETE");
  }

  /** Deletes an end user's conversations, files, memories and connected accounts. */
  async deleteEndUser(id: string, accountId?: string): Promise<{ threads: number }> {
    const q = accountId === undefined ? "" : `?accountId=${encodeURIComponent(accountId)}`;
    return this.json<{ threads: number }>(`/v1/users/${encodeURIComponent(id)}${q}`, "DELETE");
  }

  // ---------------------------------------------------------------- threads & runs

  async listThreads(): Promise<ThreadRecord[]> {
    return (await this.queryThreads()).items;
  }

  async queryThreads(opts: {
    agentId?: string;
    endUserId?: string;
    accountId?: string;
    channel?: string;
    q?: string;
    limit?: number;
    offset?: number;
  } = {}): Promise<Page<ThreadRecord>> {
    const q = new URLSearchParams();
    for (const [k, v] of Object.entries(opts)) if (v !== undefined && v !== "") q.set(k, String(v));
    const data = await this.json<{ threads: ThreadRecord[]; total?: number }>(`/v1/threads?${q.toString()}`);
    return { items: data.threads ?? [], total: data.total ?? data.threads?.length ?? 0 };
  }

  async getThread(id: string): Promise<ThreadRecord> {
    return this.json<ThreadRecord>(`/v1/threads/${encodeURIComponent(id)}`);
  }

  async listThreadEvents(threadId: string, afterSeq = 0): Promise<CanonicalEvent[]> {
    const data = await this.json<{ events: CanonicalEvent[] }>(
      `/v1/threads/${encodeURIComponent(threadId)}/events?afterSeq=${afterSeq}`,
    );
    return data.events ?? [];
  }

  async createThread(agentId: string, endUserId = "studio-user"): Promise<ThreadRecord> {
    return this.json<ThreadRecord>("/v1/threads", "POST", { agentId, endUserId });
  }

  async queryRuns(opts: {
    agentId?: string;
    accountId?: string;
    threadId?: string;
    status?: string;
    harness?: string;
    limit?: number;
    offset?: number;
  } = {}): Promise<Page<RunRecord>> {
    const q = new URLSearchParams();
    for (const [k, v] of Object.entries(opts)) if (v !== undefined && v !== "") q.set(k, String(v));
    const data = await this.json<{ runs: RunRecord[]; total: number }>(`/v1/runs?${q.toString()}`);
    return { items: data.runs ?? [], total: data.total ?? 0 };
  }

  async getRun(id: string): Promise<RunRecord> {
    return this.json<RunRecord>(`/v1/runs/${encodeURIComponent(id)}`);
  }

  async listRunEvents(id: string): Promise<CanonicalEvent[]> {
    const data = await this.json<{ events: CanonicalEvent[] }>(`/v1/runs/${encodeURIComponent(id)}/events`);
    return data.events ?? [];
  }

  async sendMessage(
    threadId: string,
    content: string,
    overrides?: { harness?: string; model?: string },
  ): Promise<{ runId: string; harness: string; model: string }> {
    return this.json<{ runId: string; harness: string; model: string }>(
      `/v1/threads/${encodeURIComponent(threadId)}/messages`,
      "POST",
      {
        content,
        ...(overrides?.harness ? { harness: overrides.harness } : {}),
        ...(overrides?.model ? { model: overrides.model } : {}),
      },
    );
  }

  /** Start a background run. With an end-user token the run uses the token's environment. */
  async createRun(
    agentId: string,
    prompt: string,
    opts: { threadId?: string; endUserId?: string; environment?: "dev" | "prod" } = {},
  ): Promise<RunRecord> {
    return this.json<RunRecord>(`/v1/agents/${encodeURIComponent(agentId)}/runs`, "POST", { prompt, ...opts });
  }

  /** Run a test set against versions, environments, harnesses or models. Poll getEval until completed. */
  async createEval(req: { agentId: string; name?: string; cases: EvalCase[]; targets?: EvalTarget[] }): Promise<EvalRecord> {
    return this.json<EvalRecord>("/v1/evals", "POST", req);
  }

  async getEval(id: string): Promise<EvalRecord> {
    return this.json<EvalRecord>(`/v1/evals/${encodeURIComponent(id)}`);
  }

  async listEvals(agentId = ""): Promise<EvalRecord[]> {
    const q = agentId ? `?agentId=${encodeURIComponent(agentId)}` : "";
    const data = await this.json<{ evals: EvalRecord[] }>(`/v1/evals${q}`);
    return data.evals ?? [];
  }

  /** The selected workspace's monthly budget (0 = none) and estimated spend this month. */
  async getSpend(): Promise<{ tenantId: string; monthStart: string; monthlyBudgetUsd: number; spentThisMonthUsd: number }> {
    return this.json("/v1/spend");
  }

  /** Admins of the organization, signed in to Studio. */
  async renameOrganization(orgId: string, name: string): Promise<void> {
    await this.json(`/v1/organizations/${encodeURIComponent(orgId)}`, "PATCH", { name });
  }

  /** A short-lived token to POST, as the form field `token`, to the operator's account page. */
  async createAccountToken(orgId: string): Promise<{ url: string; token: string }> {
    return this.json(`/v1/organizations/${encodeURIComponent(orgId)}/account-token`, "POST", {});
  }

  async listWebhooks(): Promise<Webhook[]> {
    const data = await this.json<{ webhooks: Webhook[] }>("/v1/webhooks");
    return data.webhooks ?? [];
  }

  /** Subscribe a URL. The signing secret is returned only here. */
  async createWebhook(req: {
    url: string;
    events?: WebhookEventType[];
    description?: string;
    tenantId?: string;
  }): Promise<{ webhook: Webhook; secret: string }> {
    return this.json<{ webhook: Webhook; secret: string }>("/v1/webhooks", "POST", req);
  }

  async deleteWebhook(id: string): Promise<void> {
    await this.json(`/v1/webhooks/${encodeURIComponent(id)}`, "DELETE");
  }

  async testWebhook(id: string): Promise<{ delivered: boolean; status: number; error?: string }> {
    return this.json(`/v1/webhooks/${encodeURIComponent(id)}/test`, "POST");
  }

  async listSandboxEnvironments(): Promise<{ sandboxEnvironments: SandboxEnvironment[]; packageRegistryHosts: string[] }> {
    return this.json("/v1/sandbox-environments");
  }

  /** Creates an environment, or replaces the one with this id. Needs the admin role. */
  async saveSandboxEnvironment(input: SandboxEnvironmentInput, id?: string): Promise<SandboxEnvironment> {
    return id
      ? this.json<SandboxEnvironment>(`/v1/sandbox-environments/${encodeURIComponent(id)}`, "PUT", input)
      : this.json<SandboxEnvironment>("/v1/sandbox-environments", "POST", input);
  }

  async deleteSandboxEnvironment(id: string): Promise<void> {
    await this.json(`/v1/sandbox-environments/${encodeURIComponent(id)}`, "DELETE");
  }

  /** Makes the next run install the packages and run the setup script again. */
  async rebuildSandboxEnvironment(id: string): Promise<SandboxEnvironment> {
    return this.json<SandboxEnvironment>(`/v1/sandbox-environments/${encodeURIComponent(id)}/rebuild`, "POST");
  }

  async listGitAccess(): Promise<GitAccess[]> {
    return (await this.json<{ gitAccess: GitAccess[] }>("/v1/git-access")).gitAccess;
  }

  /** Adds Git access, or replaces the entry with this id. Needs the admin role. */
  async saveGitAccess(input: GitAccessInput, id?: string): Promise<GitAccess> {
    return id ? this.json<GitAccess>(`/v1/git-access/${encodeURIComponent(id)}`, "PUT", input) : this.json<GitAccess>("/v1/git-access", "POST", input);
  }

  async deleteGitAccess(id: string): Promise<void> {
    await this.json(`/v1/git-access/${encodeURIComponent(id)}`, "DELETE");
  }

  /** Tries the credential on one repository, without changing it. */
  async testGitAccess(id: string, repository: string): Promise<{ ok: boolean; error?: string }> {
    return this.json(`/v1/git-access/${encodeURIComponent(id)}/test`, "POST", { repository });
  }

  /** Whether the GitHub App of an entry sends its events here. Needs the admin role. */
  async getGitHubAppEvents(id: string): Promise<GitHubAppEvents> {
    return this.json(`/v1/git-access/${encodeURIComponent(id)}/events`);
  }

  /** Has the GitHub App send its events here. `replace` takes the place of another address. */
  async setGitHubAppEvents(id: string, replace = false): Promise<GitHubAppEvents> {
    return this.json(`/v1/git-access/${encodeURIComponent(id)}/events`, "POST", { replace });
  }

  /** Where this workspace sends its runs' traces, or null. */
  async getTraceExport(): Promise<TraceExport | null> {
    return (await this.json<{ traceExport: TraceExport | null }>("/v1/trace-export")).traceExport;
  }

  /**
   * Send this workspace's traces to an OTLP/HTTP endpoint that accepts JSON. Fields
   * that are left out keep their value; `headers` replaces all saved headers.
   */
  async updateTraceExport(req: { endpoint?: string; headers?: Record<string, string>; enabled?: boolean; redact?: boolean }): Promise<TraceExport> {
    return (await this.json<{ traceExport: TraceExport }>("/v1/trace-export", "PUT", req)).traceExport;
  }

  async deleteTraceExport(): Promise<void> {
    await this.json("/v1/trace-export", "DELETE");
  }

  /** Send a trace with one span to the saved endpoint now. */
  async testTraceExport(): Promise<{ delivered: boolean; status: number; traceId: string; error?: string }> {
    return this.json("/v1/trace-export/test", "POST");
  }

  /**
   * Stops a run. What the agent has written so far stays in the thread. Returns the run:
   * "cancelled" once it has stopped, its own status if it had already finished, and
   * "running" if yaaf is still stopping it.
   */
  async cancelRun(runId: string): Promise<RunRecord> {
    return this.json(`/v1/runs/${encodeURIComponent(runId)}/cancel`, "POST");
  }

  /**
   * Tells an agent something while it works. Only runs with `longRunning` take messages.
   * Send a message again with the same `messageId` when you got no answer: the agent gets it
   * once. The error's code is "run_ended" if the run is over or about to end; send the
   * message to the thread then.
   */
  async sendRunMessage(runId: string, content: string, messageId?: string): Promise<{ runId: string; messageId: string }> {
    return this.json(`/v1/runs/${encodeURIComponent(runId)}/messages`, "POST", { content, ...(messageId ? { messageId } : {}) });
  }

  /** The tool calls of the workspace's running runs that wait for an approval, oldest first. */
  async listApprovals(): Promise<WaitingApproval[]> {
    const data = await this.json<{ approvals: WaitingApproval[] }>("/v1/approvals");
    return data.approvals ?? [];
  }

  async resolveApproval(
    runId: string,
    callId: string,
    approved: boolean,
    reason = "",
    editedArgs?: Record<string, unknown>,
  ): Promise<void> {
    const body: Record<string, unknown> = { approved, reason };
    if (editedArgs !== undefined) body.editedArgs = editedArgs;
    await this.json(`/v1/runs/${encodeURIComponent(runId)}/approvals/${encodeURIComponent(callId)}`, "POST", body);
  }

  async uploadAttachment(
    threadId: string,
    file: { name: string; contentType?: string; contentBase64?: string; content?: string },
  ): Promise<ArtifactInfo> {
    return this.json<ArtifactInfo>(`/v1/threads/${encodeURIComponent(threadId)}/attachments`, "POST", file);
  }

  async listArtifacts(threadId: string): Promise<ArtifactInfo[]> {
    const data = await this.json<{ artifacts: ArtifactInfo[] }>(`/v1/threads/${encodeURIComponent(threadId)}/artifacts`);
    return data.artifacts ?? [];
  }

  artifactUrl(threadId: string, name: string): string {
    const encoded = name.split("/").map(encodeURIComponent).join("/");
    return this.url(`/v1/threads/${encodeURIComponent(threadId)}/artifacts/${encoded}`);
  }

  async fetchArtifactText(threadId: string, name: string): Promise<string> {
    const encoded = name.split("/").map(encodeURIComponent).join("/");
    const res = await this.fetch(`/v1/threads/${encodeURIComponent(threadId)}/artifacts/${encoded}`);
    if (!res.ok) throw new YaafApiError(`Failed to load artifact (${res.status})`, res.status);
    return res.text();
  }

  /**
   * Fetches an artifact with this client's credentials. Use it (with
   * URL.createObjectURL) for <img> previews and downloads: a bare artifactUrl
   * carries no API key or token and gets a 401 when auth is enforced.
   */
  async fetchArtifactBlob(threadId: string, name: string): Promise<Blob> {
    const encoded = name.split("/").map(encodeURIComponent).join("/");
    const res = await this.fetch(`/v1/threads/${encodeURIComponent(threadId)}/artifacts/${encoded}`);
    if (!res.ok) throw new YaafApiError(`Failed to load artifact (${res.status})`, res.status);
    return res.blob();
  }

  /** Known tool servers, with the address and sign-in to add each to the catalog. */
  async listMCPGallery(): Promise<MCPGalleryEntry[]> {
    const data = await this.json<{ servers: MCPGalleryEntry[] }>("/v1/mcp-gallery");
    return data.servers ?? [];
  }

  /** Create or update everything a bundle describes. With dryRun, nothing changes. */
  async applyBundle(
    bundle: Bundle,
    opts: { answers?: Record<string, string>; runtime?: { harness: string; model: string }; dryRun?: boolean } = {},
  ): Promise<BundleApplyResult> {
    return this.json<BundleApplyResult>("/v1/bundles/apply", "POST", { bundle, answers: opts.answers, runtime: opts.runtime, dryRun: opts.dryRun });
  }

  /** The bundles that come with yaaf, to apply as they are and then change. */
  async listBundleTemplates(): Promise<Bundle[]> {
    const data = await this.json<{ templates: Bundle[] }>("/v1/bundle-templates");
    return data.templates ?? [];
  }

  /**
   * Makes sure the workspace has the agent that Studio's setup assistant talks to, on this
   * harness and model, and returns its id. Its tools are in-app actions only.
   */
  async ensureSetupAssistant(runtime: { harness: string; model: string }): Promise<{ agentId: string; version: number }> {
    return this.json<{ agentId: string; version: number }>("/v1/setup-assistant", "POST", runtime);
  }

  /** The bundles the workspace has applied. */
  async listBundles(): Promise<AppliedBundle[]> {
    const data = await this.json<{ bundles: AppliedBundle[] }>("/v1/bundles");
    return data.bundles ?? [];
  }

  async listOAuthTemplates(): Promise<OAuthProviderTemplate[]> {
    const data = await this.json<{ templates: OAuthProviderTemplate[] }>("/v1/oauth/templates");
    return data.templates ?? [];
  }

  async listSchedules(agentId?: string): Promise<AgentSchedule[]> {
    const q = agentId ? `?agentId=${encodeURIComponent(agentId)}` : "";
    const data = await this.json<{ schedules: AgentSchedule[] }>(`/v1/schedules${q}`);
    return data.schedules ?? [];
  }

  async createSchedule(req: {
    agentId: string;
    name?: string;
    cronExpr: string;
    prompt: string;
    endUserId?: string;
    environment?: string;
    webhookUrl?: string;
    enabled?: boolean;
  }): Promise<AgentSchedule> {
    return this.json<AgentSchedule>("/v1/schedules", "POST", req);
  }

  async setScheduleEnabled(id: string, enabled: boolean): Promise<AgentSchedule> {
    return this.json<AgentSchedule>(`/v1/schedules/${encodeURIComponent(id)}`, "PATCH", { enabled });
  }

  async deleteSchedule(id: string): Promise<void> {
    await this.json(`/v1/schedules/${encodeURIComponent(id)}`, "DELETE");
  }

  async listTriggers(agentId?: string): Promise<AgentTrigger[]> {
    const q = agentId ? `?agentId=${encodeURIComponent(agentId)}` : "";
    const data = await this.json<{ triggers: AgentTrigger[] }>(`/v1/triggers${q}`);
    return data.triggers ?? [];
  }

  /** The answer for a webhook has the trigger's signing secret, which isn't shown again. */
  async createTrigger(trigger: AgentTriggerInput): Promise<AgentTrigger> {
    return this.json<AgentTrigger>("/v1/triggers", "POST", trigger);
  }

  async updateTrigger(id: string, trigger: AgentTriggerInput): Promise<AgentTrigger> {
    return this.json<AgentTrigger>(`/v1/triggers/${encodeURIComponent(id)}`, "PUT", trigger);
  }

  async deleteTrigger(id: string): Promise<void> {
    await this.json(`/v1/triggers/${encodeURIComponent(id)}`, "DELETE");
  }

  /** Makes a new signing secret. The old one stops working at once. */
  async renewTriggerSecret(id: string): Promise<AgentTrigger> {
    return this.json<AgentTrigger>(`/v1/triggers/${encodeURIComponent(id)}/secret`, "POST");
  }

  /** Shows what an event would do, without starting the agent. */
  async testTrigger(id: string, event: unknown): Promise<{ starts: boolean; reason?: string; prompt?: string }> {
    return this.json(`/v1/triggers/${encodeURIComponent(id)}/test`, "POST", event);
  }

  async listWork(filter: { agentId?: string; status?: WorkStatus; closed?: boolean; limit?: number } = {}): Promise<Work[]> {
    const q = new URLSearchParams();
    if (filter.agentId) q.set("agentId", filter.agentId);
    if (filter.status) q.set("status", filter.status);
    if (filter.closed !== undefined) q.set("closed", String(filter.closed));
    if (filter.limit) q.set("limit", String(filter.limit));
    const data = await this.json<{ work: Work[] }>(`/v1/work${q.size ? `?${q}` : ""}`);
    return data.work ?? [];
  }

  async getWork(id: string): Promise<Work> {
    return this.json<Work>(`/v1/work/${encodeURIComponent(id)}`);
  }

  /** Starts a lead agent, which can give tasks to other agents. */
  async startWork(work: WorkInput): Promise<Work> {
    return this.json<Work>("/v1/work", "POST", work);
  }

  /** Work that stopped at a limit goes on if there is room again. */
  async setWorkLimits(id: string, limits: Partial<WorkLimits>): Promise<Work> {
    return this.json<Work>(`/v1/work/${encodeURIComponent(id)}`, "PATCH", { limits });
  }

  async listCollections(): Promise<{ collections: KnowledgeCollection[]; usage: KnowledgeUsage }> {
    return this.json(`/v1/knowledge`);
  }

  async getCollection(id: string): Promise<KnowledgeCollection & { sources: KnowledgeSource[] }> {
    return this.json(`/v1/knowledge/${encodeURIComponent(id)}`);
  }

  async createCollection(input: { name: string; description?: string }): Promise<KnowledgeCollection & { sources: KnowledgeSource[] }> {
    return this.json(`/v1/knowledge`, "POST", input);
  }

  async updateCollection(id: string, input: { name?: string; description?: string }): Promise<KnowledgeCollection & { sources: KnowledgeSource[] }> {
    return this.json(`/v1/knowledge/${encodeURIComponent(id)}`, "PATCH", input);
  }

  /** Deletes it with all its documents. */
  async deleteCollection(id: string): Promise<void> {
    await this.json<void>(`/v1/knowledge/${encodeURIComponent(id)}`, "DELETE");
  }

  /** It can't be changed later. */
  async createKnowledgeSource(collection: string, input: KnowledgeSourceInput): Promise<KnowledgeSource> {
    return this.json(`/v1/knowledge/${encodeURIComponent(collection)}/sources`, "POST", input);
  }

  /** Looks for changes in a repository or on web pages now. */
  async refreshKnowledgeSource(collection: string, source: string): Promise<KnowledgeSync> {
    return this.json(`${sourcePath(collection, source)}/refresh`, "POST");
  }

  async deleteKnowledgeSource(collection: string, source: string): Promise<void> {
    await this.json<void>(sourcePath(collection, source), "DELETE");
  }

  /** Documents by name, without their texts. `next` is set if there are more: pass it as `after`. */
  async listDocuments(collection: string, source: string, opts: { after?: string; limit?: number } = {}): Promise<{ documents: KnowledgeDocument[]; next?: string }> {
    const q = new URLSearchParams();
    if (opts.after) q.set("after", opts.after);
    if (opts.limit) q.set("limit", String(opts.limit));
    return this.json(`${sourcePath(collection, source)}/documents${q.size ? `?${q}` : ""}`);
  }

  async getDocument(collection: string, source: string, id: string): Promise<KnowledgeDocument> {
    return this.json(`${sourcePath(collection, source)}/documents/${encodeURIComponent(id)}`);
  }

  /** Uploads a text or HTML file, in place of the document with this name. */
  async putDocument(collection: string, source: string, doc: { name: string; body: Blob | string; title?: string; url?: string }): Promise<KnowledgeDocument> {
    const q = new URLSearchParams({ name: doc.name });
    if (doc.title) q.set("title", doc.title);
    if (doc.url) q.set("url", doc.url);
    const type = typeof doc.body === "string" ? "text/plain" : doc.body.type;
    return this.check<KnowledgeDocument>(
      await this.fetch(`${sourcePath(collection, source)}/documents?${q}`, { method: "PUT", body: doc.body, headers: { "Content-Type": type || "application/octet-stream" } }),
    );
  }

  async deleteDocument(collection: string, source: string, id: string): Promise<void> {
    await this.json<void>(`${sourcePath(collection, source)}/documents/${encodeURIComponent(id)}`, "DELETE");
  }

  /** What a run for this account and in these repositories would find. */
  async searchCollection(id: string, input: { query: string; accountId?: string; repositories?: string[] }): Promise<KnowledgeHit[]> {
    const out = await this.json<{ hits: KnowledgeHit[] }>(`/v1/knowledge/${encodeURIComponent(id)}/search`, "POST", input);
    return out.hits;
  }

  /** Tells the lead agent something, which starts it again if it isn't working. */
  async sendWorkMessage(id: string, text: string): Promise<Work> {
    return this.json<Work>(`/v1/work/${encodeURIComponent(id)}/messages`, "POST", { text });
  }

  async finishWork(id: string): Promise<Work> {
    return this.json<Work>(`/v1/work/${encodeURIComponent(id)}/done`, "POST");
  }

  /** Stops all of its runs. */
  async cancelWork(id: string): Promise<Work> {
    return this.json<Work>(`/v1/work/${encodeURIComponent(id)}/cancel`, "POST");
  }

  async listJobs(): Promise<BackgroundJob[]> {
    const data = await this.json<{ jobs: BackgroundJob[] }>("/v1/jobs");
    return data.jobs ?? [];
  }

  async rotateVaultKey(req: {
    keyVersion: string;
  }): Promise<{ rotated: boolean; keyVersion: string; secretsRotated: number; tokensRotated: number; note?: string }> {
    return this.json("/v1/vault/rotate", "POST", req);
  }

  async listMemory(scope = "", query = ""): Promise<MemoryEntry[]> {
    const q = new URLSearchParams();
    if (scope) q.set("scope", scope);
    if (query) q.set("query", query);
    const data = await this.json<{ entries: MemoryEntry[] }>(`/v1/memory?${q.toString()}`);
    return data.entries ?? [];
  }

  // ---------------------------------------------------------------- OAuth, MCP & Governance

  async listOAuthProviders(): Promise<OAuthProviderSummary[]> {
    return (await this.getOAuthProviders()).providers;
  }

  /** The workspace's OAuth apps, and the redirect URL to register its own ones with. */
  async getOAuthProviders(): Promise<{ providers: OAuthProviderSummary[]; callbackUrl: string }> {
    const data = await this.json<{ providers?: OAuthProviderSummary[]; callbackUrl?: string }>("/v1/oauth/providers");
    return { providers: data.providers ?? [], callbackUrl: data.callbackUrl ?? "" };
  }

  async registerOAuthProvider(cfg: {
    name: string;
    clientId: string;
    clientSecret?: string;
    authUrl: string;
    tokenUrl: string;
    scopes?: string[];
    tokenAuth?: "basic";
  }): Promise<void> {
    await this.json("/v1/oauth/providers", "POST", cfg);
  }

  /** Every OAuth provider the workspace can use, and whether the workspace has an account connected there. */
  async listWorkspaceConnections(): Promise<WorkspaceConnection[]> {
    const data = await this.json<{ connections?: WorkspaceConnection[] }>("/v1/connections");
    return data.connections ?? [];
  }

  /** Starts connecting the workspace's account at a provider. Open the returned address to sign in. Admins only. */
  async connectWorkspaceAccount(provider: string, scopes?: string[]): Promise<string> {
    const data = await this.json<{ connectUrl: string }>(`/v1/connections/${encodeURIComponent(provider)}/connect`, "POST", scopes?.length ? { scopes } : {});
    return data.connectUrl;
  }

  /** Removes the workspace's account at a provider. Admins only. */
  async disconnectWorkspaceAccount(provider: string): Promise<void> {
    await this.json(`/v1/connections/${encodeURIComponent(provider)}`, "DELETE");
  }

  async deleteOAuthProvider(name: string): Promise<void> {
    await this.json(`/v1/oauth/providers/${encodeURIComponent(name)}`, "DELETE");
  }

  async listMCPServers(): Promise<MCPServerRecord[]> {
    const data = await this.json<{ servers: MCPServerRecord[] }>("/v1/mcp-servers");
    return data.servers ?? [];
  }

  async createMCPServer(req: {
    name: string;
    description?: string;
    url: string;
    transport?: string;
    auth: MCPServerSpec["auth"];
    enabled?: boolean;
    accessMode?: "opt-in" | "all";
    allowedAgentIds?: string[];
    discover?: boolean;
  }): Promise<MCPServerRecord> {
    return this.json<MCPServerRecord>("/v1/mcp-servers", "POST", req);
  }

  async updateMCPServer(id: string, patch: Partial<MCPServerRecord>): Promise<MCPServerRecord> {
    return this.json<MCPServerRecord>(`/v1/mcp-servers/${encodeURIComponent(id)}`, "PUT", patch);
  }

  async grantMCPServerAccess(id: string, agentId: string): Promise<MCPServerRecord> {
    return this.json<MCPServerRecord>(`/v1/mcp-servers/${encodeURIComponent(id)}/grant`, "POST", { agentId });
  }

  async deleteMCPServer(id: string): Promise<void> {
    await this.json(`/v1/mcp-servers/${encodeURIComponent(id)}`, "DELETE");
  }

  async discoverMCPServer(id: string): Promise<{
    server: MCPServerRecord;
    ok: boolean;
    error?: string;
    latencyMs: number;
    tools: DiscoveredMCPTool[];
  }> {
    return this.json(`/v1/mcp-servers/${encodeURIComponent(id)}/discover`, "POST");
  }

  async testMCPServer(req: { url: string; auth: MCPServerSpec["auth"] }): Promise<{
    ok: boolean;
    error?: string;
    latencyMs: number;
    tools: DiscoveredMCPTool[];
  }> {
    return this.json("/v1/mcp-servers/test", "POST", req);
  }

  async getToolGovernance(): Promise<WorkspaceToolGovernance> {
    return this.json<WorkspaceToolGovernance>("/v1/governance/tool-policies");
  }

  async updateToolGovernance(cfg: WorkspaceToolGovernance): Promise<WorkspaceToolGovernance> {
    return this.json<WorkspaceToolGovernance>("/v1/governance/tool-policies", "PUT", cfg);
  }

  async simulateToolPolicy(req: {
    toolName: string;
    /** The command to try, when toolName is the shell. */
    command?: string;
    agentId?: string;
    agentRules?: ToolPolicyRule[];
  }): Promise<{ toolName: string; canonicalToolName: string; decision: ToolPolicyDecision }> {
    return this.json("/v1/governance/tool-policies/simulate", "POST", req);
  }

  async listSecrets(): Promise<WorkspaceSecretSummary[]> {
    const data = await this.json<{ secrets: WorkspaceSecretSummary[] }>("/v1/secrets");
    return data.secrets ?? [];
  }

  async storeSecret(req: { name: string; value: string; description?: string }): Promise<void> {
    await this.json("/v1/secrets", "POST", req);
  }

  async deleteSecret(name: string): Promise<void> {
    await this.json(`/v1/secrets/${encodeURIComponent(name)}`, "DELETE");
  }

  /** Harnesses with their suggested models, defaults and readiness. */
  async listModels(): Promise<HarnessCatalogEntry[]> {
    const data = await this.json<{ harnesses?: HarnessCatalogEntry[] }>("/v1/models");
    return data.harnesses ?? [];
  }

  async listModelProviders(): Promise<{ providers: ModelProviderConfig[]; zeroSecretProxy: boolean }> {
    const data = await this.json<{ providers: ModelProviderConfig[]; zeroSecretProxy?: boolean }>("/v1/model-providers");
    return { providers: data.providers ?? [], zeroSecretProxy: Boolean(data.zeroSecretProxy) };
  }

  async updateModelProvider(
    provider: ModelProviderID,
    patch: { enabled?: boolean; baseUrl?: string; defaultModel?: string; apiKey?: string; clearApiKey?: boolean },
  ): Promise<ModelProviderConfig> {
    return this.json<ModelProviderConfig>(`/v1/model-providers/${encodeURIComponent(provider)}`, "PUT", patch);
  }

  async testModelProvider(
    provider: ModelProviderID,
    override?: { baseUrl?: string; apiKey?: string },
  ): Promise<{
    ok: boolean;
    error?: string;
    latencyMs: number;
    models: string[];
    provider: ModelProviderConfig;
  }> {
    return this.json(`/v1/model-providers/${encodeURIComponent(provider)}/test`, "POST", override ?? {});
  }

  // ---------------------------------------------------------------- Fleet deployment & lifecycle

  async deployCluster(req: DeployClusterRequest): Promise<DeployClusterResult> {
    return this.json<DeployClusterResult>("/v1/fleet/clusters", "POST", req);
  }

  async drainCluster(id: string, draining: boolean): Promise<ClusterInfo> {
    return this.json<ClusterInfo>(`/v1/fleet/clusters/${encodeURIComponent(id)}/drain`, "POST", { draining });
  }

  async rotateClusterToken(id: string): Promise<{ clusterId: string; joinToken: string }> {
    return this.json(`/v1/fleet/clusters/${encodeURIComponent(id)}/rotate-token`, "POST");
  }

  async deleteCluster(id: string): Promise<void> {
    await this.json(`/v1/fleet/clusters/${encodeURIComponent(id)}`, "DELETE");
  }

  async getVertexSetup(): Promise<VertexSetup> {
    return this.json<VertexSetup>("/v1/fleet/vertex-setup");
  }

  async listClusterDeployments(): Promise<DeploymentJob[]> {
    const data = await this.json<{ deployments: DeploymentJob[] }>("/v1/fleet/deployments");
    return data.deployments ?? [];
  }

  async getClusterDeployment(id: string): Promise<DeploymentJob> {
    return this.json<DeploymentJob>(`/v1/fleet/deployments/${encodeURIComponent(id)}`);
  }

  async listUserConnections(userId: string): Promise<UserConnectionSummary[]> {
    const data = await this.json<{ connections: UserConnectionSummary[] }>(
      `/v1/users/${encodeURIComponent(userId)}/connections`,
    );
    return data.connections ?? [];
  }

  async disconnectUserConnection(userId: string, provider: string): Promise<void> {
    await this.json(`/v1/users/${encodeURIComponent(userId)}/connections/${encodeURIComponent(provider)}`, "DELETE");
  }

  /**
   * Follow a thread's events. Pass `afterSeq` to resume after the last event you
   * already have (for example after swapping in a fresh token), so nothing is
   * replayed. Returns a function that closes the stream.
   *
   * With a token or API key the stream is read with fetch, so the credential
   * travels in a header like every other request. Without one (Studio, which
   * signs in with a session cookie) it uses EventSource.
   */
  subscribeThread(
    threadId: string,
    onEvent: (ev: CanonicalEvent) => void,
    onStatusChange?: (status: ConnectionState) => void,
    opts: { afterSeq?: number } = {},
  ): () => void {
    const afterSeq = opts.afterSeq && opts.afterSeq > 0 ? Math.floor(opts.afterSeq) : 0;
    const streamPath = (after: number) =>
      `/v1/threads/${encodeURIComponent(threadId)}/stream${after > 0 ? `?afterSeq=${after}` : ""}`;
    const dispatch = (type: string | undefined, data: string): CanonicalEvent | undefined => {
      let ev: CanonicalEvent;
      try {
        ev = JSON.parse(data) as CanonicalEvent;
      } catch {
        return undefined; // ignore a malformed chunk
      }
      if (!STREAM_EVENT_TYPES.has(type || ev.type)) return undefined;
      onEvent(ev);
      return ev;
    };
    onStatusChange?.("connecting");
    if (this.apiKey) {
      return this.subscribeWithFetch(streamPath, afterSeq, dispatch, onStatusChange);
    }

    const es = new EventSource(this.url(streamPath(afterSeq)), {
      withCredentials: this.credentials === "include",
    });
    es.onopen = () => onStatusChange?.("open");
    // EventSource retries on its own (resuming with Last-Event-ID), except
    // after an HTTP error such as a 401, when it closes for good.
    es.onerror = () => onStatusChange?.(es.readyState === EventSource.CLOSED ? "closed" : "reconnecting");
    const handler = (e: MessageEvent) => {
      dispatch(e.type, String(e.data));
    };
    for (const t of STREAM_EVENT_TYPES) {
      es.addEventListener(t, handler);
    }
    return () => es.close();
  }

  /** Server-sent events over fetch, so the stream can carry auth headers. */
  private subscribeWithFetch(
    streamPath: (afterSeq: number) => string,
    afterSeq: number,
    dispatch: (type: string | undefined, data: string) => CanonicalEvent | undefined,
    onStatusChange?: (status: ConnectionState) => void,
  ): () => void {
    const ctrl = new AbortController();
    let lastSeq = afterSeq;
    let failures = 0;
    let stopped = false;
    let timer: ReturnType<typeof setTimeout> | undefined;

    const retry = () => {
      if (stopped) return;
      onStatusChange?.("reconnecting");
      const delay = Math.min(30_000, 1_000 * 2 ** Math.min(failures, 5));
      failures++;
      timer = setTimeout(() => void connect(), delay);
    };

    const connect = async () => {
      if (stopped) return;
      let res: Response;
      try {
        res = await fetch(this.url(streamPath(lastSeq)), {
          credentials: this.credentials,
          cache: "no-store",
          signal: ctrl.signal,
          headers: this.headers({ Accept: "text/event-stream" }),
        });
      } catch {
        retry();
        return;
      }
      if (!res.ok || !res.body) {
        // Like EventSource: a rejected request (expired token, no access) ends
        // the stream for good. Server-side trouble is retried.
        if (res.status >= 500 || res.status === 429) retry();
        else if (!stopped) onStatusChange?.("closed");
        return;
      }
      onStatusChange?.("open");
      const reader = res.body.getReader();
      const decoder = new TextDecoder();
      let buf = "";
      let data: string[] = [];
      let type: string | undefined;
      try {
        for (;;) {
          const { value, done } = await reader.read();
          if (done) break;
          failures = 0;
          buf += decoder.decode(value, { stream: true });
          const lines = buf.split(/\r\n|\r|\n/);
          buf = lines.pop() ?? "";
          for (const line of lines) {
            if (line === "") {
              if (data.length) {
                const ev = dispatch(type, data.join("\n"));
                if (ev && ev.seq > lastSeq) lastSeq = ev.seq;
              }
              data = [];
              type = undefined;
            } else if (line.startsWith("data:")) {
              data.push(line.slice(line[5] === " " ? 6 : 5));
            } else if (line.startsWith("event:")) {
              type = line.slice(6).trim();
            }
            // Comments (": ping") and id: lines need nothing: seq is in the payload.
          }
        }
      } catch {
        // Network drop or abort: handled below.
      }
      retry();
    };

    void connect();
    return () => {
      stopped = true;
      if (timer) clearTimeout(timer);
      ctrl.abort();
    };
  }
}

const STREAM_EVENT_TYPES = new Set([
  "run.started",
  "handoff.applied",
  "message.delta",
  "message.completed",
  "reasoning.delta",
  "tool.call.started",
  "tool.call.result",
  "interrupt.approval_required",
  "interrupt.approval_resolved",
  "interrupt.action_required",
  "interrupt.action_resolved",
  "interrupt.auth_required",
  "interrupt.auth_resolved",
  "policy.warning",
  "policy.blocked",
  "artifact.created",
  "subagent.spawned",
  "subagent.event",
  "usage.metrics",
  "run.completed",
  "run.failed",
  "run.cancelled",
]);

function isJwt(v: string): boolean {
  return v.split(".").length === 3;
}
