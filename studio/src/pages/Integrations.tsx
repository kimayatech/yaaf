import React, { useEffect, useMemo, useRef, useState } from "react";
import { Link, useNavigate, useParams, useSearch } from "@tanstack/react-router";
import { useWizardClose } from "../lib/useWizardClose";
import type {
  DiscoveredMCPTool,
  MCPGalleryEntry,
  MCPServerRecord,
  MCPServerSpec,
  ModelProviderConfig,
  ToolPolicyAction,
  ToolPolicyDecision,
  ToolPolicyRule,
  WorkspaceToolGovernance,
} from "@yaaf-ai/react";
import {
  CheckCircle2,
  ChevronRight,
  Cpu,
  FolderGit2,
  KeyRound,
  Link2Off,
  Lock,
  Play,
  Plug,
  Plus,
  RefreshCw,
  Shield,
  ShieldCheck,
  Trash2,
  Wrench,
} from "lucide-react";
import {
  activeSpecOf,
  useAgents,
  useGitAccess,
  useConnections,
  useCreateMCPServer,
  useDeleteMCPServer,
  useDeleteOAuthProvider,
  useDeleteSecret,
  useDisconnectProvider,
  useDiscoverMCPServer,
  useMCPServers,
  useModelProviders,
  useOAuthProviders,
  useWorkspaceConnections,
  useDisconnectWorkspaceAccount,
  useConnectWorkspaceAccount,
  useOAuthTemplates,
  useMCPGallery,
  useRegisterOAuthProvider,
  useSecrets,
  useSimulateToolPolicy,
  useStoreSecret,
  useTestMCPServer,
  useTestModelProvider,
  useToolGovernance,
  useUpdateMCPServer,
  useUpdateModelProvider,
  useUpdateToolGovernance,
} from "../api/hooks";
import { useCan } from "../auth";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import {
  Badge,
  Button,
  Card,
  CardBody,
  CardHeader,
  Collapse,
  CopyButton,
  Dialog,
  DialogContent,
  EmptyState,
  Field,
  HarnessBadge,
  IconButton,
  Input,
  Select,
  Skeleton,
  Switch,
  SwitchRow,
  TabCount,
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
  Wizard,
  useToast,
  cn,
} from "../ui";
import { relativeTime } from "../lib/format";
import { RoleGate, SectionTitle } from "../components/app/common";
import { ErrorState, InlineError } from "../components/app/ErrorState";
import { PolicyActionBadge, ToolPolicyEditor, isShellPattern } from "../components/app/ToolPolicyEditor";
import { friendlyMessage } from "../lib/errors";
import { GitAccessTab } from "./GitAccess";

const INTEGRATION_TABS = ["mcp", "models", "governance", "oauth", "git", "secrets"];

export const IntegrationsPage: React.FC = () => {
  const can = useCan();
  const isAdmin = can("admin");
  const isDev = can("developer");
  const toast = useToast();

  const mcpServers = useMCPServers();
  const modelProviders = useModelProviders();
  const governance = useToolGovernance();
  const providers = useOAuthProviders();
  const connections = useConnections(isDev);
  const secrets = useSecrets(isDev);
  const agents = useAgents();
  const gitAccess = useGitAccess();

  // ?tab=models deep-links from setup prompts elsewhere in Studio, also
  // when this page is already open.
  // The tab is in the URL (?tab=models) so it can be linked and survives reloads.
  const search = useSearch({ from: "/shell/integrations" });
  const navigate = useNavigate({ from: "/integrations" });
  const tab = search.tab && INTEGRATION_TABS.includes(search.tab) ? search.tab : "models";
  const setTab = (v: string) => void navigate({ search: { tab: v === "models" ? undefined : v }, replace: true });
  const [editingModelProvider, setEditingModelProvider] = useState<ModelProviderConfig | null>(null);
  const [oauthDialogOpen, setOAuthDialogOpen] = useState(false);
  const [secretDialogOpen, setSecretDialogOpen] = useState(false);

  const allDiscoveredTools = useMemo(() => {
    const out: string[] = [];
    for (const s of mcpServers.data ?? []) {
      for (const t of s.discoveredTools ?? []) {
        out.push(`${s.name}:${t.name}`);
      }
    }
    return out;
  }, [mcpServers.data]);

  const usageByServer = useMemo(() => {
    const m = new Map<string, { id: string; name: string }[]>();
    for (const a of agents.data ?? []) {
      const spec = activeSpecOf(a);
      for (const s of spec?.tools?.mcpServers ?? []) {
        const key = s.name.toLowerCase();
        const list = m.get(key) ?? [];
        list.push({ id: a.id, name: spec?.metadata?.name || a.id });
        m.set(key, list);
      }
    }
    return m;
  }, [agents.data]);

  const quickAddRule = (toolPattern: string, action: ToolPolicyAction) => {
    setTab("governance");
    toast({ title: `Tool rules for ${toolPattern}`, description: `Add a rule with the action "${action}" below.` });
  };

  return (
    <Page>
      <PageHeader
        title="Integrations"
        description="Model providers, MCP tools and their policies, OAuth apps, Git access and vault secrets your agents use."
        actions={
          <RoleGate min="admin">
            <Button variant="primary" onClick={() => void navigate({ to: "/integrations/mcp/new" })} data-testid="connect-mcp-btn">
              <Plus /> Connect MCP server
            </Button>
          </RoleGate>
        }
      />
      <PageBody>
        <Tabs value={tab} onValueChange={setTab}>
          <TabsList>
            <TabsTrigger value="models" data-testid="integrations-tab-models">
              <Cpu className="size-3.5" />
              Model providers
              <TabCount>{modelProviders.data?.providers.filter((p) => p.source !== "unconfigured").length ?? 0}</TabCount>
            </TabsTrigger>
            <TabsTrigger value="mcp" data-testid="integrations-tab-mcp">
              <Plug className="size-3.5" />
              MCP servers
              <TabCount>{mcpServers.data?.length ?? 0}</TabCount>
            </TabsTrigger>
            <TabsTrigger value="governance" data-testid="integrations-tab-governance">
              <Shield className="size-3.5" />
              Tool rules
              <TabCount>{governance.data?.rules?.length ?? 0}</TabCount>
            </TabsTrigger>
            <TabsTrigger value="oauth" data-testid="integrations-tab-oauth">
              <KeyRound className="size-3.5" />
              OAuth providers
              <TabCount>{providers.data?.providers.length ?? 0}</TabCount>
            </TabsTrigger>
            <TabsTrigger value="git" data-testid="integrations-tab-git">
              <FolderGit2 className="size-3.5" />
              Git access
              <TabCount>{gitAccess.data?.length ?? 0}</TabCount>
            </TabsTrigger>
            {isDev && (
              <TabsTrigger value="secrets" data-testid="integrations-tab-secrets">
                <Lock className="size-3.5" />
                Workspace secrets
                <TabCount>{secrets.data?.length ?? 0}</TabCount>
              </TabsTrigger>
            )}
          </TabsList>

          <TabsContent value="mcp">
            <MCPCatalogTab
              servers={mcpServers.data ?? []}
              isPending={mcpServers.isPending}
              error={mcpServers.isError && !mcpServers.data ? mcpServers.error : undefined}
              onRetry={() => void mcpServers.refetch()}
              retrying={mcpServers.isFetching}
              isAdmin={isAdmin}
              isDev={isDev}
              usageByServer={usageByServer}
              onAdd={() => void navigate({ to: "/integrations/mcp/new" })}
              onEdit={(s) => void navigate({ to: "/integrations/mcp/$serverId/edit", params: { serverId: s.id } })}
              onQuickRule={quickAddRule}
            />
          </TabsContent>

          <TabsContent value="models">
            <ModelProvidersTab
              providers={modelProviders.data?.providers ?? []}
              zeroSecretProxy={modelProviders.data?.zeroSecretProxy ?? true}
              isPending={modelProviders.isPending}
              error={modelProviders.isError && !modelProviders.data ? modelProviders.error : undefined}
              onRetry={() => void modelProviders.refetch()}
              retrying={modelProviders.isFetching}
              isAdmin={isAdmin}
              isDev={isDev}
              onConfigure={setEditingModelProvider}
            />
          </TabsContent>

          <TabsContent value="governance">
            <ToolGovernanceTab
              governance={governance.data}
              isPending={governance.isPending}
              error={governance.isError && !governance.data ? governance.error : undefined}
              onRetry={() => void governance.refetch()}
              retrying={governance.isFetching}
              isAdmin={isAdmin}
              agents={agents.data ?? []}
              discoveredTools={allDiscoveredTools}
            />
          </TabsContent>

          <TabsContent value="oauth">
            <OAuthProvidersTab
              providers={providers.data?.providers ?? []}
              connections={connections.data ?? []}
              isPending={providers.isPending}
              error={providers.isError && !providers.data ? providers.error : undefined}
              onRetry={() => void providers.refetch()}
              retrying={providers.isFetching}
              connectionsQuery={connections}
              isAdmin={isAdmin}
              onAdd={() => setOAuthDialogOpen(true)}
            />
          </TabsContent>

          <TabsContent value="git">
            <GitAccessTab isAdmin={isAdmin} />
          </TabsContent>

          <TabsContent value="secrets">
            {isDev ? (
              <WorkspaceSecretsTab
                secrets={secrets.data ?? []}
                isPending={secrets.isPending}
                error={secrets.isError && !secrets.data ? secrets.error : undefined}
                onRetry={() => void secrets.refetch()}
                retrying={secrets.isFetching}
                isAdmin={isAdmin}
                onAdd={() => setSecretDialogOpen(true)}
              />
            ) : (
              // Viewers can't list secrets; a link to this tab explains why instead of showing nothing.
              <Card data-testid="secrets-permission-state">
                <EmptyState
                  icon={<Lock />}
                  title="Workspace secrets are hidden"
                  description="Only developers and admins can see the workspace's secrets. Ask a workspace admin for the Developer role."
                />
              </Card>
            )}
          </TabsContent>
        </Tabs>

        <OAuthProviderDialog open={oauthDialogOpen} callbackUrl={providers.data?.callbackUrl ?? ""} onClose={() => setOAuthDialogOpen(false)} />
        <WorkspaceSecretDialog open={secretDialogOpen} onClose={() => setSecretDialogOpen(false)} />
        <ModelProviderDialog provider={editingModelProvider} onClose={() => setEditingModelProvider(null)} />
      </PageBody>
    </Page>
  );
};

/* ============================================================================
 * Tab 1: Workspace MCP Server Catalog & Live Tool Discovery
 * ========================================================================== */

const MCPCatalogTab: React.FC<{
  servers: MCPServerRecord[];
  isPending: boolean;
  error?: unknown;
  onRetry: () => void;
  retrying: boolean;
  isAdmin: boolean;
  isDev: boolean;
  usageByServer: Map<string, { id: string; name: string }[]>;
  onAdd: () => void;
  onEdit: (s: MCPServerRecord) => void;
  onQuickRule: (toolPattern: string, action: ToolPolicyAction) => void;
}> = ({ servers, isPending, error, onRetry, retrying, isAdmin, isDev, usageByServer, onAdd, onEdit, onQuickRule }) => {
  const updateMCP = useUpdateMCPServer();
  const deleteMCP = useDeleteMCPServer();
  const discoverMCP = useDiscoverMCPServer();
  const toast = useToast();
  const [expanded, setExpanded] = useState<Set<string>>(new Set());

  const toggleExpand = (id: string) =>
    setExpanded((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });

  if (isPending) return <Skeleton className="h-44" />;
  if (error) {
    return (
      <Card>
        <ErrorState error={error} what="MCP servers" onRetry={onRetry} retrying={retrying} />
      </Card>
    );
  }
  if (servers.length === 0) {
    return (
      <Card>
        <EmptyState
          icon={<Plug />}
          title="No workspace MCP servers yet"
          description="Connect an MCP server once, then choose which agents can use it."
          action={
            isAdmin ? (
              <Button variant="primary" onClick={onAdd}>
                <Plus /> Connect MCP server
              </Button>
            ) : undefined
          }
        />
      </Card>
    );
  }

  return (
    <div className="flex flex-col gap-4" data-testid="mcp-catalog-list">
      {servers.map((s) => {
        const isOpen = expanded.has(s.id);
        const tools = s.discoveredTools ?? [];
        const usedBy = usageByServer.get(s.name.toLowerCase()) ?? [];
        const statusTone =
          s.lastStatus === "healthy" ? "success" : s.lastStatus === "error" ? "danger" : "outline";

        return (
          <Card key={s.id} data-testid={`mcp-server-card-${s.name}`}>
            <CardHeader
              title={
                <span className="flex flex-wrap items-center gap-2">
                  <span className="font-mono">{s.name}</span>
                  <Badge tone={statusTone} dot>
                    {s.lastStatus === "healthy"
                      ? `Connected${s.lastLatencyMs ? ` · ${s.lastLatencyMs}ms` : ""}`
                      : s.lastStatus === "error"
                        ? "Error"
                        : "Untested"}
                  </Badge>
                  <Badge tone={s.auth.type === "end-user-oauth" ? "accent" : "outline"}>
                    {s.auth.type === "end-user-oauth"
                      ? `End-user OAuth · ${s.auth.provider}`
                      : s.auth.type === "workspace-oauth"
                        ? `Workspace account · ${s.auth.provider}`
                        : s.auth.type === "workspace-secret"
                        ? `Vault secret · ${s.auth.secretRef || "?"}`
                        : "No auth"}
                  </Badge>
                  {!s.enabled && <Badge>Disabled</Badge>}
                </span>
              }
              description={
                <span className="flex flex-wrap items-center gap-x-3 gap-y-0.5">
                  <span className="font-mono text-xs">{s.url}</span>
                  {s.description && <span>· {s.description}</span>}
                </span>
              }
              actions={
                <div className="flex flex-wrap items-center gap-2">
                  {isDev && (
                    <Button
                      size="sm"
                      variant="secondary"
                      loading={discoverMCP.isPending && discoverMCP.variables === s.id}
                      data-testid={`discover-mcp-${s.name}`}
                      onClick={() =>
                        discoverMCP.mutate(s.id, {
                          onSuccess: (res) => {
                            setExpanded((prev) => new Set(prev).add(s.id));
                            if (res.ok) {
                              toast({
                                title: `Discovered ${res.tools.length} tool${res.tools.length === 1 ? "" : "s"} on ${s.name}`,
                                description: `Responded in ${res.latencyMs}ms.`,
                                tone: "success",
                              });
                            } else {
                              toast({ title: `Couldn't reach ${s.name}`, description: res.error, tone: "danger" });
                            }
                          },
                          onError: (e) => toast({ title: "Discovery failed", description: friendlyMessage(e), tone: "danger" }),
                        })
                      }
                    >
                      <RefreshCw /> Discover tools
                    </Button>
                  )}
                  {isAdmin && (
                    <>
                      <Switch
                        checked={s.enabled}
                        aria-label={`Enable ${s.name}`}
                        onCheckedChange={(enabled) =>
                          updateMCP.mutate(
                            { id: s.id, patch: { enabled } },
                            {
                              onSuccess: () => toast({ title: enabled ? `Enabled ${s.name}` : `Disabled ${s.name}`, tone: "success" }),
                              onError: (e) => toast({ title: "Update failed", description: friendlyMessage(e), tone: "danger" }),
                            },
                          )
                        }
                      />
                      <Button size="sm" variant="ghost" onClick={() => onEdit(s)}>
                        Edit
                      </Button>
                      <IconButton
                        label={`Delete ${s.name}`}
                        size="sm"
                        icon={<Trash2 />}
                        onClick={() =>
                          deleteMCP.mutate(s.id, {
                            onSuccess: () => toast({ title: `Removed ${s.name}`, tone: "success" }),
                            onError: (e) => toast({ title: "Couldn't remove server", description: friendlyMessage(e), tone: "danger" }),
                          })
                        }
                      />
                    </>
                  )}
                </div>
              }
            />
            <CardBody className="flex flex-col gap-3 pt-0">
              {s.lastError && (
                <div className="rounded-sm border border-danger/30 bg-danger-subtle px-3 py-2 text-xs text-danger">
                  Last connection error: {s.lastError}
                </div>
              )}
              <div>
                <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-fg-muted">
                  <div className="flex flex-wrap items-center gap-3">
                    <span>
                      Access:{" "}
                      <strong className="font-medium text-fg">
                        {s.accessMode === "all"
                          ? "All agents"
                          : s.allowedAgentIds && s.allowedAgentIds.length > 0
                            ? `Opt-in · ${s.allowedAgentIds.length} agent${s.allowedAgentIds.length === 1 ? "" : "s"}`
                            : "Opt-in · No agents"}
                      </strong>
                    </span>
                    {usedBy.length > 0 && (
                      <span className="flex items-center gap-1.5">
                        Used by:
                        {usedBy.map((a) => (
                          <Link key={a.id} to="/agents/$agentId/build" params={{ agentId: a.id }} className="text-accent-text hover:underline">
                            {a.name}
                          </Link>
                        ))}
                      </span>
                    )}
                    {s.lastCheckedAt && <span>Checked {relativeTime(s.lastCheckedAt)}</span>}
                  </div>
                  <button
                    type="button"
                    onClick={() => toggleExpand(s.id)}
                    className="inline-flex cursor-pointer items-center gap-1 font-medium text-fg-secondary hover:text-fg"
                    data-testid={`toggle-tools-${s.name}`}
                  >
                    <ChevronRight className={cn("size-3.5 transition-transform", isOpen && "rotate-90")} />
                    <Wrench className="size-3.5" />
                    {tools.length} discovered tool{tools.length === 1 ? "" : "s"}
                  </button>
                </div>
                <Collapse open={isOpen}>
                  <div className="mt-3 rounded-sm border border-line bg-canvas" data-testid={`discovered-tools-${s.name}`}>
                    {tools.length === 0 ? (
                      <div className="px-3 py-4 text-center text-xs text-fg-muted">
                        No tools listed yet. Click <strong>Discover tools</strong> to ask the server for them.
                      </div>
                    ) : (
                      <ul className="divide-y divide-line-subtle">
                        {tools.map((t) => (
                          <li key={t.name} className="flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-xs">
                            <div className="flex min-w-0 flex-1 flex-col gap-0.5">
                              <span className="font-mono font-medium text-fg">
                                {s.name}:{t.name}
                              </span>
                              {t.description && <span className="text-fg-muted">{t.description}</span>}
                            </div>
                            {isAdmin && (
                              <Button
                                size="sm"
                                variant="ghost"
                                onClick={() => onQuickRule(`${s.name}:${t.name}`, "approve")}
                              >
                                Govern
                              </Button>
                            )}
                          </li>
                        ))}
                      </ul>
                    )}
                  </div>
                </Collapse>
              </div>
            </CardBody>
          </Card>
        );
      })}
    </div>
  );
};

/* ============================================================================
 * Tab 2: Workspace Tool Governance & Policy Simulator
 * ========================================================================== */

const ToolGovernanceTab: React.FC<{
  governance?: WorkspaceToolGovernance;
  isPending: boolean;
  error?: unknown;
  onRetry: () => void;
  retrying: boolean;
  isAdmin: boolean;
  agents: Array<{ id: string; latestVersion: number; versions: Record<string, { metadata?: { name?: string } }> }>;
  discoveredTools: string[];
}> = ({ governance, isPending, error, onRetry, retrying, isAdmin, agents, discoveredTools }) => {
  const updateGov = useUpdateToolGovernance();
  const simulate = useSimulateToolPolicy();
  const toast = useToast();

  const [allowCustom, setAllowCustom] = useState(true);
  const [defaultAction, setDefaultAction] = useState<ToolPolicyAction>("allow");
  const [rules, setRules] = useState<ToolPolicyRule[]>([]);
  const [dirty, setDirty] = useState(false);

  const [simTool, setSimTool] = useState("github:delete_repo");
  const [simCommand, setSimCommand] = useState("");
  const [simAgentId, setSimAgentId] = useState("");
  const [simResult, setSimResult] = useState<{ canonicalToolName: string; decision: ToolPolicyDecision } | null>(null);

  useEffect(() => {
    if (governance) {
      setAllowCustom(governance.allowCustomMcpServers);
      setDefaultAction(governance.defaultAction || "allow");
      setRules(governance.rules ?? []);
      setDirty(false);
    }
  }, [governance]);

  if (isPending) return <Skeleton className="h-56" />;
  if (error) {
    return (
      <Card>
        <ErrorState error={error} what="tool rules" onRetry={onRetry} retrying={retrying} />
      </Card>
    );
  }

  const save = () => {
    updateGov.mutate(
      {
        allowCustomMcpServers: allowCustom,
        defaultAction,
        rules,
      },
      {
        onSuccess: () => {
          setDirty(false);
          toast({ title: "Workspace tool rules saved", tone: "success" });
        },
        onError: (e) => toast({ title: "Couldn't save tool rules", description: friendlyMessage(e), tone: "danger" }),
      },
    );
  };

  const runSim = () => {
    if (!simTool.trim()) return;
    simulate.mutate(
      { toolName: simTool.trim(), command: (isShellPattern(simTool) && simCommand) || undefined, agentId: simAgentId || undefined },
      {
        onSuccess: (res) => setSimResult({ canonicalToolName: res.canonicalToolName, decision: res.decision }),
        onError: (e) => toast({ title: "Simulation failed", description: friendlyMessage(e), tone: "danger" }),
      },
    );
  };

  return (
    <div className="flex flex-col gap-6">
      <Card>
        <CardHeader
          title="Workspace tool rules"
          description="yaaf checks these rules before every tool call. An agent can't override a workspace rule that blocks a call or asks for approval."
          actions={
            isAdmin ? (
              <Button
                variant="primary"
                disabled={!dirty}
                loading={updateGov.isPending}
                onClick={save}
                data-testid="save-governance-btn"
              >
                Save rules
              </Button>
            ) : undefined
          }
        />
        <CardBody className="flex flex-col gap-5">
          <div className="grid gap-4 md:grid-cols-2">
            <div className="rounded-sm border border-line-subtle bg-subtle px-3">
              <SwitchRow
                id="allow-custom-mcp"
                label="Allow custom MCP servers"
                description="When off, agents can only use MCP servers that are enabled in the workspace catalog."
                checked={allowCustom}
                disabled={!isAdmin}
                onCheckedChange={(v) => {
                  setAllowCustom(v);
                  setDirty(true);
                }}
              />
            </div>
            <Field
              label="Default action for unmatched tools"
              htmlFor="ws-default-action"
              hint="Applied when no workspace or agent rule matches a tool call."
            >
              <Select
                id="ws-default-action"
                data-testid="governance-default-action"
                disabled={!isAdmin}
                value={defaultAction}
                onChange={(e) => {
                  setDefaultAction(e.target.value as ToolPolicyAction);
                  setDirty(true);
                }}
              >
                <option value="allow">Allow</option>
                <option value="warn">Warn &amp; allow</option>
                <option value="approve">Require approval</option>
                <option value="block">Block</option>
              </Select>
            </Field>
          </div>

          <div className="flex flex-col gap-2">
            <SectionTitle>Rules (the strictest match wins: block, approve, warn, allow)</SectionTitle>
            <ToolPolicyEditor
              rules={rules}
              scope="workspace"
              readOnly={!isAdmin}
              suggestions={discoveredTools}
              testIdPrefix="ws-policy"
              onChange={(next) => {
                setRules(next);
                setDirty(true);
              }}
            />
          </div>
        </CardBody>
      </Card>

      <Card>
        <CardHeader
          title="Policy simulator"
          description="See what the saved workspace rules, and an agent's own if you pick one, do with a tool name or pattern."
        />
        <CardBody className="flex flex-col gap-3">
          <div className="grid gap-3 md:grid-cols-[1fr_220px_auto] md:items-end">
            <Field label="Tool name" htmlFor="sim-tool-input">
              <Input
                id="sim-tool-input"
                data-testid="sim-tool-input"
                className="font-mono"
                value={simTool}
                placeholder="e.g. github:delete_repo or workspace:bash"
                onChange={(e) => setSimTool(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    e.preventDefault();
                    runSim();
                  }
                }}
              />
            </Field>
            <Field label="Agent (optional)" htmlFor="sim-agent-select">
              <Select id="sim-agent-select" value={simAgentId} onChange={(e) => setSimAgentId(e.target.value)}>
                <option value="">Workspace rules only</option>
                {agents.map((a) => (
                  <option key={a.id} value={a.id}>
                    {a.versions[String(a.latestVersion)]?.metadata?.name || a.id}
                  </option>
                ))}
              </Select>
            </Field>
            <Button variant="secondary" loading={simulate.isPending} onClick={runSim} data-testid="sim-run-btn">
              <Play /> Simulate
            </Button>
          </div>
          {isShellPattern(simTool) && (
            <Field label="Command" htmlFor="sim-command-input" hint="Rules for single commands apply to each command in the line.">
              <Input
                id="sim-command-input"
                data-testid="sim-command-input"
                className="font-mono"
                value={simCommand}
                placeholder="e.g. npm test && git push"
                onChange={(e) => setSimCommand(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    e.preventDefault();
                    runSim();
                  }
                }}
              />
            </Field>
          )}
          {simResult && (
            <div
              className="animate-reveal flex flex-wrap items-center gap-3 rounded-sm border border-line bg-subtle px-3 py-2.5 text-[13px]"
              data-testid="sim-result"
            >
              <PolicyActionBadge action={simResult.decision.action} />
              <span className="font-mono text-xs text-fg">{simResult.canonicalToolName}</span>
              <span className="text-xs text-fg-secondary">{simResult.decision.reason}</span>
              {simResult.decision.matchedRule?.pattern && (
                <Badge tone="outline" className="ml-auto font-mono">
                  {simResult.decision.source}: {simResult.decision.matchedRule.pattern} {simResult.decision.matchedRule.command}
                </Badge>
              )}
            </div>
          )}
        </CardBody>
      </Card>
    </div>
  );
};

/**
 * The workspace's own account at a provider. An admin connects it once, and tool servers
 * with "Workspace account" auth use it for every call.
 */
/** Accounts that are still connected although their OAuth app was removed, so that an admin can end them. */
const LeftoverWorkspaceAccounts: React.FC<{ isAdmin: boolean }> = ({ isAdmin }) => {
  const left = (useWorkspaceConnections().data ?? []).filter((c) => c.providerRemoved);
  if (left.length === 0) return null;
  return (
    <Card data-testid="leftover-workspace-accounts">
      <CardHeader
        title="Accounts without an OAuth app"
        description="The OAuth apps of these workspace accounts were removed. An account from an app shared with every workspace stays in use until its token runs out. One from this workspace's own app stops working at the next call. Disconnect them to remove them now."
      />
      <div className="flex flex-col gap-2 px-4 pb-4 text-[13px]">
        {left.map((c) => (
          <div key={c.provider} className="flex flex-col gap-1">
            <span className="font-medium capitalize text-fg">{c.provider}</span>
            <WorkspaceAccountRow provider={c.provider} isAdmin={isAdmin} removed />
          </div>
        ))}
      </div>
    </Card>
  );
};

const WorkspaceAccountRow: React.FC<{ provider: string; isAdmin: boolean; removed?: boolean }> = ({ provider, isAdmin, removed }) => {
  const connections = useWorkspaceConnections();
  const disconnect = useDisconnectWorkspaceAccount();
  const start = useConnectWorkspaceAccount();
  const toast = useToast();
  const [opening, setOpening] = useState(false);
  const refetch = connections.refetch;
  // The sign-in happens in another window, which says so when it is done. Coming back to
  // this one asks again too, for a window that couldn't say.
  useEffect(() => {
    const done = (e: MessageEvent) => {
      if ((e.data as { type?: string } | null)?.type === "yaaf:oauth_complete") void refetch();
    };
    const back = () => void refetch();
    window.addEventListener("message", done);
    window.addEventListener("focus", back);
    return () => {
      window.removeEventListener("message", done);
      window.removeEventListener("focus", back);
    };
  }, [refetch]);
  const conn = connections.data?.find((c) => c.provider === provider);
  const connect = async () => {
    // Opened before the request, or the browser takes it for a pop-up nobody asked for.
    const win = window.open("", "_blank");
    setOpening(true);
    try {
      const url = await start.mutateAsync(provider);
      if (win) win.location.href = url;
      else window.location.href = url;
    } catch (e) {
      win?.close();
      toast({ title: "Couldn't start the sign-in", description: friendlyMessage(e), tone: "danger" });
    } finally {
      setOpening(false);
    }
  };
  return (
    <div
      className="flex items-center justify-between gap-2 rounded-sm border border-line-subtle bg-subtle px-3 py-2 text-xs text-fg-secondary"
      data-testid={`workspace-account-${provider}`}
    >
      <span>
        {connections.isError && !connections.data
          ? "Couldn't load the workspace account"
          : conn?.connected
            ? `Workspace account connected ${conn.connectedAt ? relativeTime(conn.connectedAt) : ""}`
            : "No workspace account connected"}
      </span>
      {isAdmin &&
        (conn?.connected ? (
          <Button
            size="sm"
            variant="ghost"
            data-testid={`workspace-account-disconnect-${provider}`}
            onClick={() =>
              disconnect.mutate(provider, {
                onSuccess: () => toast({ title: `Disconnected the workspace's ${provider} account`, tone: "success" }),
                onError: (e) => toast({ title: "Couldn't disconnect", description: friendlyMessage(e), tone: "danger" }),
              })
            }
          >
            <Link2Off /> Disconnect
          </Button>
        ) : removed ? null : (
          <Button size="sm" variant="secondary" loading={opening} onClick={() => void connect()} data-testid={`workspace-account-connect-${provider}`}>
            Connect
          </Button>
        ))}
    </div>
  );
};

/* ============================================================================
 * Tab 3: OAuth Providers & End-User Connections
 * ========================================================================== */

const OAuthProvidersTab: React.FC<{
  providers: Array<{ name: string; clientId: string; authUrl: string; tokenUrl: string; scopes?: string[]; shared?: boolean }>;
  connections: Array<{ provider: string; connectedAt: string }>;
  isPending: boolean;
  error?: unknown;
  onRetry: () => void;
  retrying: boolean;
  connectionsQuery: { isError: boolean; error: unknown; isFetching: boolean; refetch: () => Promise<unknown> };
  isAdmin: boolean;
  onAdd: () => void;
}> = ({ providers, connections, isPending, error, onRetry, retrying, connectionsQuery, isAdmin, onAdd }) => {
  const disconnect = useDisconnectProvider();
  const deleteProvider = useDeleteOAuthProvider();
  const toast = useToast();

  return (
    <div className="flex flex-col gap-4">
      <div className="flex items-center justify-between gap-2">
        <SectionTitle>OAuth apps</SectionTitle>
        {isAdmin && (
          <Button size="sm" variant="secondary" onClick={onAdd} data-testid="add-oauth-provider-btn">
            <Plus /> Register OAuth provider
          </Button>
        )}
      </div>
      <InlineError q={connectionsQuery} what="your connections" />
      <LeftoverWorkspaceAccounts isAdmin={isAdmin} />
      {isPending ? (
        <Skeleton className="h-28" />
      ) : error ? (
        <Card>
          <ErrorState error={error} what="OAuth providers" onRetry={onRetry} retrying={retrying} />
        </Card>
      ) : providers.length === 0 ? (
        <Card>
          <EmptyState
            icon={<KeyRound />}
            title="No OAuth providers"
            description="Register an OAuth app so end users can connect their own accounts."
          />
        </Card>
      ) : (
        <div className="grid gap-4 md:grid-cols-2" data-testid="oauth-providers">
          {providers.map((p) => {
            const conn = connections.find((c) => c.provider === p.name);
            return (
              <Card key={p.name}>
                <CardHeader
                  title={<span className="capitalize">{p.name}</span>}
                  description={<span className="font-mono text-xs">client {p.clientId}</span>}
                  actions={
                    <div className="flex items-center gap-1.5">
                      {conn ? <Badge tone="success" dot>Connected</Badge> : <Badge tone="outline">Not connected</Badge>}
                      {p.shared && <Badge title="Set up by whoever runs this yaaf server. Register one with the same name to use your own.">Shared</Badge>}
                      {isAdmin && !p.shared && (
                        <IconButton
                          label={`Delete ${p.name}`}
                          size="sm"
                          icon={<Trash2 />}
                          onClick={() =>
                            deleteProvider.mutate(p.name, {
                              onSuccess: () => toast({ title: `Removed ${p.name}`, tone: "success" }),
                              onError: (e) => toast({ title: "Couldn't remove provider", description: friendlyMessage(e), tone: "danger" }),
                            })
                          }
                        />
                      )}
                    </div>
                  }
                />
                <div className="flex flex-col gap-3 px-4 pb-4 text-[13px]">
                  <div className="flex flex-wrap gap-1">
                    {(p.scopes ?? []).map((s) => (
                      <Badge key={s} className="font-mono">
                        {s}
                      </Badge>
                    ))}
                  </div>
                  <WorkspaceAccountRow provider={p.name} isAdmin={isAdmin} />
                  {conn && (
                    <div className="flex items-center justify-between gap-2 rounded-sm border border-line-subtle bg-subtle px-3 py-2 text-xs text-fg-secondary">
                      <span>Your Studio test user connected {relativeTime(conn.connectedAt)}</span>
                      <Button
                        size="sm"
                        variant="ghost"
                        onClick={() =>
                          disconnect.mutate(p.name, {
                            onSuccess: () => toast({ title: `Disconnected ${p.name}`, tone: "success" }),
                            onError: (e) => toast({ title: "Couldn't disconnect", description: friendlyMessage(e), tone: "danger" }),
                          })
                        }
                      >
                        <Link2Off /> Disconnect
                      </Button>
                    </div>
                  )}
                </div>
              </Card>
            );
          })}
        </div>
      )}
    </div>
  );
};

/* ============================================================================
 * Tab 4: Encrypted Workspace Secrets (for workspace-secret MCP auth)
 * ========================================================================== */

const WorkspaceSecretsTab: React.FC<{
  secrets: Array<{ name: string; description?: string; updatedAt: string }>;
  isPending: boolean;
  error?: unknown;
  onRetry: () => void;
  retrying: boolean;
  isAdmin: boolean;
  onAdd: () => void;
}> = ({ secrets, isPending, error, onRetry, retrying, isAdmin, onAdd }) => {
  const deleteSecret = useDeleteSecret();
  const toast = useToast();

  return (
    <div className="flex flex-col gap-4">
      <div className="flex items-center justify-between gap-2">
        <SectionTitle>Workspace secrets, encrypted with AES-256-GCM</SectionTitle>
        {isAdmin && (
          <Button size="sm" variant="secondary" onClick={onAdd} data-testid="add-secret-btn">
            <Plus /> Add secret
          </Button>
        )}
      </div>
      {isPending ? (
        <Skeleton className="h-28" />
      ) : error ? (
        <Card>
          <ErrorState error={error} what="secrets" onRetry={onRetry} retrying={retrying} />
        </Card>
      ) : secrets.length === 0 ? (
        <Card>
          <EmptyState
            icon={<Lock />}
            title="No workspace secrets stored"
            description="Store API keys or service tokens here. yaaf's MCP proxy adds them to tool calls, so workers never see them."
          />
        </Card>
      ) : (
        <Card>
          <ul className="divide-y divide-line-subtle" data-testid="secrets-list">
            {secrets.map((sec) => (
              <li key={sec.name} className="flex items-center justify-between gap-3 px-4 py-3 text-[13px]">
                <div className="flex min-w-0 flex-col">
                  <span className="font-mono font-medium text-fg">{sec.name}</span>
                  <span className="text-xs text-fg-muted">
                    {sec.description || "Encrypted secret reference"} · updated {relativeTime(sec.updatedAt)}
                  </span>
                </div>
                {isAdmin && (
                  <IconButton
                    label={`Delete secret ${sec.name}`}
                    size="sm"
                    icon={<Trash2 />}
                    onClick={() =>
                      deleteSecret.mutate(sec.name, {
                        onSuccess: () => toast({ title: `Deleted secret ${sec.name}`, tone: "success" }),
                        onError: (e) => toast({ title: "Couldn't delete secret", description: friendlyMessage(e), tone: "danger" }),
                      })
                    }
                  />
                )}
              </li>
            ))}
          </ul>
        </Card>
      )}
    </div>
  );
};

/* ============================================================================
 * Dialogs: Connect MCP Server, Register OAuth Provider, Store Secret
 * ========================================================================== */

/** Full-page "Connect MCP server" wizard at /integrations/mcp/new and /integrations/mcp/$serverId/edit. */
export const MCPServerWizardPage: React.FC = () => {
  const params = useParams({ strict: false }) as { serverId?: string };
  const servers = useMCPServers();
  const agents = useAgents();
  const providers = useOAuthProviders();
  const can = useCan();
  // Viewers can't list secrets (the request would be a 403), and can't use the wizard anyway.
  const secrets = useSecrets(can("developer"));
  const close = useWizardClose("/integrations", { tab: "mcp" });
  const server = params.serverId ? servers.data?.find((x) => x.id === params.serverId) : undefined;
  const state = useMemo(
    () => (params.serverId ? (server ? { mode: "edit" as const, server } : null) : { mode: "create" as const }),
    // Keyed on the id: a background refetch must not reset what is being edited.
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [params.serverId, server?.id],
  );
  // Stable lists, so the form's defaults are set once rather than on every refetch.
  const providerKey = (providers.data?.providers ?? []).map((p) => p.name).join("\n");
  const secretKey = (secrets.data ?? []).map((x) => x.name).join("\n");
  const oauthProviders = useMemo(() => (providerKey ? providerKey.split("\n") : []), [providerKey]);
  const secretNames = useMemo(() => (secretKey ? secretKey.split("\n") : []), [secretKey]);
  if (params.serverId && !server) {
    return servers.isPending ? null : (
      <Page>
        <PageBody>
          <Card className="p-6 text-[13px] text-fg-secondary">This MCP server no longer exists.</Card>
        </PageBody>
      </Page>
    );
  }
  return (
    <MCPServerWizard
      state={state}
      onClose={close}
      agents={agents.data ?? []}
      oauthProviders={oauthProviders}
      secretNames={secretNames}
      listsLoaded={{ oauth: providers.isSuccess, secrets: secrets.isSuccess }}
    />
  );
};

const MCP_STEPS = [
  { id: "server", title: "Server", hint: "Name and URL" },
  { id: "auth", title: "Authentication", hint: "How yaaf signs in" },
  { id: "test", title: "Test & discover", hint: "Check it answers" },
  { id: "access", title: "Agent access", hint: "Who can use it" },
];

const MCP_STEP_HELP: Record<string, string> = {
  server: "A remote MCP server that speaks Streamable HTTP. Tools appear to agents as name:tool.",
  auth: "Credentials stay in the vault and are added by yaaf's MCP proxy; they never reach the agent's sandbox.",
  test: "yaaf connects with these settings and lists the server's tools. You can save without a test, but it catches most mistakes.",
  access: "Opt-in keeps the server hidden from every agent until you grant it.",
};

const AUTH_OPTIONS: { value: MCPServerSpec["auth"]["type"]; title: string; description: string }[] = [
  { value: "none", title: "None", description: "The server is public or sits on a private network." },
  { value: "end-user-oauth", title: "End-user OAuth", description: "Each user connects their own account the first time a tool needs it." },
  { value: "workspace-oauth", title: "Workspace account", description: "One account that an admin connected for the whole workspace, under OAuth providers." },
  { value: "workspace-secret", title: "Workspace secret", description: "One shared bearer token from the vault, for service accounts." },
];

const MCPServerWizard: React.FC<{
  state: { mode: "create" | "edit"; server?: MCPServerRecord } | null;
  onClose: () => void;
  agents: Array<{ id: string; latestVersion: number; versions: Record<string, { metadata?: { name?: string } }> }>;
  oauthProviders: string[];
  secretNames: string[];
  /** Whether each list was read. Until then nothing can be called missing. */
  listsLoaded: { oauth: boolean; secrets: boolean };
}> = ({ state, onClose, agents, oauthProviders, secretNames, listsLoaded }) => {
  const [step, setStep] = useState(0);
  const createMCP = useCreateMCPServer();
  const updateMCP = useUpdateMCPServer();
  const testMCP = useTestMCPServer();
  const toast = useToast();

  const [name, setName] = useState("");
  const [description, setDescription] = useState("");
  const [url, setUrl] = useState("");
  const [authType, setAuthType] = useState<MCPServerSpec["auth"]["type"]>("none");
  const [provider, setProvider] = useState("");
  const [scopes, setScopes] = useState("");
  const [secretRef, setSecretRef] = useState("");
  const [sendIdentity, setSendIdentity] = useState(false);
  const [accessMode, setAccessMode] = useState<"opt-in" | "all">("opt-in");
  const [allowedAgentIds, setAllowedAgentIds] = useState<string[]>([]);
  const [testResult, setTestResult] = useState<{ ok: boolean; latencyMs: number; tools: DiscoveredMCPTool[]; error?: string } | null>(null);
  const gallery = useMCPGallery(state?.mode === "create");
  const accounts = useWorkspaceConnections();
  const [known, setKnown] = useState<MCPGalleryEntry | null>(null);
  const applyKnown = (g: MCPGalleryEntry) => {
    setKnown(g);
    setName(g.name);
    setDescription(g.description);
    setUrl(g.url);
    setAuthType(g.auth.type);
    setProvider(g.auth.provider ?? "");
    setScopes((g.auth.scopes ?? []).join(", "));
    setSecretRef(g.auth.secretRef ?? "");
    setSendIdentity(false);
  };

  useEffect(() => {
    if (!state) return;
    setTestResult(null);
    setKnown(null);
    const s = state.server;
    if (s) {
      setName(s.name);
      setDescription(s.description ?? "");
      setUrl(s.url);
      setAuthType(s.auth.type);
      setProvider(s.auth.provider ?? "");
      setScopes((s.auth.scopes ?? []).join(", "));
      setSecretRef(s.auth.secretRef ?? "");
      setSendIdentity(s.auth.sendIdentity ?? false);
      setAccessMode(s.accessMode === "all" ? "all" : "opt-in");
      setAllowedAgentIds(s.allowedAgentIds ?? []);
    } else {
      setName("");
      setDescription("");
      setUrl("");
      setAuthType("none");
      setProvider("");
      setScopes("");
      setSecretRef("");
      setSendIdentity(false);
      setAccessMode("opt-in");
      setAllowedAgentIds([]);
    }
  }, [state]);
  // Suggest the first provider and secret once they load, without touching other fields.
  useEffect(() => {
    if (state?.mode === "create") setProvider((p) => p || oauthProviders[0] || "");
  }, [state, oauthProviders]);
  useEffect(() => {
    if (state?.mode === "create") setSecretRef((r) => r || secretNames[0] || "");
  }, [state, secretNames]);

  const buildAuth = (): MCPServerSpec["auth"] => {
    if (authType === "end-user-oauth") {
      return {
        type: "end-user-oauth",
        provider: provider.trim(),
        scopes: scopes.split(",").map((x) => x.trim()).filter(Boolean),
      };
    }
    if (authType === "workspace-oauth") {
      return { type: "workspace-oauth", provider: provider.trim() };
    }
    if (authType === "workspace-secret") {
      return { type: "workspace-secret", secretRef: secretRef.trim(), ...(sendIdentity ? { sendIdentity } : {}) };
    }
    return { type: "none" };
  };

  const valid = /^[a-z0-9][a-z0-9-_]*$/i.test(name.trim()) && /^https?:\/\//.test(url.trim());

  // Each test is tied to the settings it ran with; a result for older settings is dropped.
  const testKey = JSON.stringify([url.trim(), authType, provider.trim(), scopes, secretRef.trim()]);
  const latestKey = useRef(testKey);
  latestKey.current = testKey;
  useEffect(() => setTestResult(null), [testKey]);
  // The settings of the test in flight. A test for settings that have since
  // changed no longer counts as running, so it can't block testing the new ones.
  const [pendingKey, setPendingKey] = useState<string | null>(null);
  const testing = testMCP.isPending && pendingKey === testKey;
  const runTest = () => {
    setTestResult(null);
    const key = testKey;
    setPendingKey(key);
    testMCP.mutate(
      { url: url.trim(), auth: buildAuth() },
      {
        onSuccess: (res) => latestKey.current === key && setTestResult(res),
        onError: (e) => latestKey.current === key && setTestResult({ ok: false, latencyMs: 0, tools: [], error: friendlyMessage(e) }),
        onSettled: () => setPendingKey((k) => (k === key ? null : k)),
      },
    );
  };

  const save = () => {
    if (!valid || !state) return;
    const payload = {
      name: name.trim(),
      description: description.trim(),
      url: url.trim(),
      transport: "streamable-http",
      auth: buildAuth(),
      accessMode,
      allowedAgentIds: accessMode === "all" ? [] : allowedAgentIds,
    };
    if (state.mode === "create") {
      createMCP.mutate(
        { ...payload, enabled: true, discover: true },
        {
          onSuccess: (rec) => {
            toast({
              title: `Connected ${rec.name}`,
              description: rec.discoveredTools?.length ? `Discovered ${rec.discoveredTools.length} tools.` : undefined,
              tone: "success",
            });
            onClose();
          },
          onError: (e) => toast({ title: "Couldn't connect MCP server", description: friendlyMessage(e), tone: "danger" }),
        },
      );
    } else if (state.server) {
      updateMCP.mutate(
        { id: state.server.id, patch: payload },
        {
          onSuccess: () => {
            toast({ title: `Updated ${payload.name}`, tone: "success" });
            onClose();
          },
          onError: (e) => toast({ title: "Couldn't update MCP server", description: friendlyMessage(e), tone: "danger" }),
        },
      );
    }
  };

  const urlValid = /^https?:\/\//.test(url.trim());
  const nameValid = /^[a-z0-9][a-z0-9-_]*$/i.test(name.trim());
  const editing = state?.mode === "edit";
  const stepId = MCP_STEPS[step].id;
  const canContinue = stepId === "server" ? nameValid && urlValid : true;
  const can = useCan();
  const orig = state?.server;
  const dirty = orig
    ? name !== orig.name ||
      description !== (orig.description ?? "") ||
      url !== orig.url ||
      authType !== orig.auth.type ||
      provider !== (orig.auth.provider ?? "") ||
      scopes !== (orig.auth.scopes ?? []).join(", ") ||
      secretRef !== (orig.auth.secretRef ?? "") ||
      sendIdentity !== (orig.auth.sendIdentity ?? false) ||
      accessMode !== (orig.accessMode === "all" ? "all" : "opt-in") ||
      allowedAgentIds.join() !== (orig.allowedAgentIds ?? []).join()
    : Boolean(name || url || description);
  const goTo = (i: number) => {
    setStep(i);
    // Entering the test step runs the test once, so the result is waiting.
    if (MCP_STEPS[i].id === "test" && !testResult && !testing && urlValid) runTest();
  };

  return (
    <Wizard
      title={editing ? `Edit ${state?.server?.name}` : "Connect MCP server"}
      steps={MCP_STEPS}
      step={step}
      onStepChange={goTo}
      reachable={valid ? MCP_STEPS.length - 1 : 0}
      completed={valid ? MCP_STEPS.map((_, i) => i).filter((i) => i < step || (editing && i !== step)) : []}
      canContinue={stepId === "access" ? valid : canContinue}
      onClose={onClose}
      dirty={dirty}
      allowed={can("admin")}
      deniedMessage="Connecting and editing MCP servers needs the Admin role."
      finishLabel={editing ? "Save changes" : "Connect server"}
      onFinish={save}
      finishing={createMCP.isPending || updateMCP.isPending}
      finishTestId="save-catalog-mcp-btn"
      description={MCP_STEP_HELP[stepId]}
      data-testid="mcp-server-wizard"
      actions={
        stepId === "test" ? (
          <Button disabled={!urlValid} loading={testing} onClick={runTest} data-testid="test-mcp-btn">
            <RefreshCw /> Test again
          </Button>
        ) : undefined
      }
      aside={
        <Card>
          <CardHeader title="Summary" />
          <CardBody>
            <dl className="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-2 text-[13px]">
              <dt className="text-fg-muted">Name</dt>
              <dd className="break-all font-mono text-fg">{name || "—"}</dd>
              <dt className="text-fg-muted">URL</dt>
              <dd className="break-all font-mono text-xs text-fg">{url || "—"}</dd>
              <dt className="text-fg-muted">Auth</dt>
              <dd className="text-fg">{AUTH_OPTIONS.find((o) => o.value === authType)?.title}</dd>
              <dt className="text-fg-muted">Tools</dt>
              <dd className="text-fg">{testResult?.ok ? testResult.tools.length : state?.server?.discoveredTools?.length ?? "Not tested"}</dd>
              <dt className="text-fg-muted">Access</dt>
              <dd className="text-fg">{accessMode === "all" ? "All agents" : `${allowedAgentIds.length} agent${allowedAgentIds.length === 1 ? "" : "s"}`}</dd>
            </dl>
          </CardBody>
        </Card>
      }
    >
      {stepId === "server" && (
        <>
          {!editing && (gallery.data ?? []).length > 0 && (
            <div className="flex flex-col gap-1.5" data-testid="mcp-gallery">
              <span className="text-xs font-medium text-fg-secondary">Start from a known server</span>
              <div className="flex flex-wrap gap-1.5">
                {(gallery.data ?? []).map((g) => (
                  <Button
                    key={g.key}
                    size="sm"
                    variant={known?.key === g.key ? "primary" : "secondary"}
                    data-testid={`mcp-gallery-${g.key}`}
                    aria-pressed={known?.key === g.key}
                    onClick={() => applyKnown(g)}
                  >
                    {g.displayName}
                  </Button>
                ))}
              </div>
              {known && (
                <p className="text-xs text-fg-muted" data-testid="mcp-gallery-note">
                  {known.notes}{" "}
                  {known.auth.type === "workspace-oauth" && known.auth.provider && listsLoaded.oauth && !oauthProviders.includes(known.auth.provider) && (
                    <span data-testid="mcp-gallery-missing">This workspace has no OAuth app named {known.auth.provider} yet. </span>
                  )}
                  {known.auth.type === "workspace-oauth" &&
                    known.auth.provider &&
                    oauthProviders.includes(known.auth.provider) &&
                    accounts.isSuccess &&
                    !accounts.data.some((c) => c.provider === known.auth.provider && c.connected) && (
                      <span data-testid="mcp-gallery-missing">The workspace's {known.auth.provider} account isn't connected yet. </span>
                    )}
                  {known.auth.type === "workspace-secret" && known.auth.secretRef && listsLoaded.secrets && !secretNames.includes(known.auth.secretRef) && (
                    <span data-testid="mcp-gallery-missing">This workspace has no secret named {known.auth.secretRef} yet. </span>
                  )}
                  <a className="underline" href={known.docsUrl} target="_blank" rel="noreferrer">
                    {known.displayName}'s guide
                  </a>
                </p>
              )}
            </div>
          )}
          <Field label="Server name" htmlFor="cat-mcp-name" hint="Letters, numbers, dashes. Tools appear as name:tool, e.g. github:create_issue.">
            <Input id="cat-mcp-name" data-testid="cat-mcp-name" className="font-mono" value={name} onChange={(e) => setName(e.target.value)} placeholder="github" />
          </Field>
          <Field label="MCP Streamable HTTP URL" htmlFor="cat-mcp-url">
            <Input id="cat-mcp-url" data-testid="cat-mcp-url" className="font-mono" placeholder="https://mcp.example.com/mcp" value={url} onChange={(e) => setUrl(e.target.value)} />
          </Field>
          <Field label="Description" htmlFor="cat-mcp-desc" hint="Optional. Shown to admins when they opt agents in.">
            <Input id="cat-mcp-desc" value={description} onChange={(e) => setDescription(e.target.value)} placeholder="What tools does this server provide?" />
          </Field>
        </>
      )}
      {stepId === "auth" && (
        <>
          <fieldset className="grid gap-3 sm:grid-cols-3" data-testid="cat-mcp-auth">
            <legend className="sr-only">Authentication</legend>
            {AUTH_OPTIONS.map((o) => (
              <label
                key={o.value}
                data-testid={`cat-mcp-auth-${o.value}`}
                className={`flex cursor-pointer flex-col gap-1.5 rounded-lg border p-4 transition-colors ${
                  authType === o.value ? "border-accent bg-accent-subtle" : "border-line bg-surface hover:border-line-strong"
                }`}
              >
                <input
                  type="radio"
                  name="mcp-auth"
                  className="sr-only"
                  checked={authType === o.value}
                  onChange={() => setAuthType(o.value)}
                />
                <span className="text-[13px] font-medium text-fg">{o.title}</span>
                <span className="text-xs text-fg-muted">{o.description}</span>
              </label>
            ))}
          </fieldset>
          {authType === "end-user-oauth" && (
            <div className="animate-reveal grid gap-4 md:grid-cols-2">
              <Field label="OAuth provider" htmlFor="cat-mcp-provider">
                <Input id="cat-mcp-provider" value={provider} onChange={(e) => setProvider(e.target.value)} placeholder="github" />
              </Field>
              <Field label="Scopes" htmlFor="cat-mcp-scopes" hint="Comma separated">
                <Input id="cat-mcp-scopes" value={scopes} onChange={(e) => setScopes(e.target.value)} placeholder="repo:read, issues:write" />
              </Field>
            </div>
          )}
          {authType === "workspace-oauth" && (
            <Field
              className="animate-reveal"
              label="OAuth provider"
              htmlFor="cat-mcp-workspace-provider"
              hint="Connect the workspace's account under OAuth providers. Every call to this server uses it, whoever the end user is."
            >
              <Input
                id="cat-mcp-workspace-provider"
                value={provider}
                onChange={(e) => setProvider(e.target.value)}
                placeholder="github"
                list="oauth-provider-options"
              />
              <datalist id="oauth-provider-options">
                {oauthProviders.map((n) => (
                  <option key={n} value={n} />
                ))}
              </datalist>
            </Field>
          )}
          {authType === "workspace-secret" && (
            <Field className="animate-reveal" label="Vault secret reference" htmlFor="cat-mcp-secret" hint="yaaf's MCP proxy adds it to each call. It never enters the sandbox.">
              <Input id="cat-mcp-secret" className="font-mono" value={secretRef} onChange={(e) => setSecretRef(e.target.value)} placeholder="linear-api-key" list="vault-secret-options" />
              <datalist id="vault-secret-options">
                {secretNames.map((n) => (
                  <option key={n} value={n} />
                ))}
              </datalist>
            </Field>
          )}
          {authType === "workspace-secret" && (
            <SwitchRow
              label="Send the user's identity"
              description="Adds the end user's id and their customer account to each call, as X-Yaaf-End-User-Id and X-Yaaf-Account-Id. For your own tool servers that check who may see what."
              checked={sendIdentity}
              onCheckedChange={setSendIdentity}
              id="cat-mcp-send-identity"
            />
          )}
        </>
      )}
      {stepId === "test" && (
        <>
          {testing && <div className="rounded-sm border border-line bg-surface p-3 text-xs text-fg-muted">Connecting to {url}…</div>}
          {!testResult && !testing && (
            <div className="animate-reveal rounded-sm border border-dashed border-line p-4 text-xs text-fg-muted">
              Not tested yet.{" "}
              <Button variant="link" size="sm" onClick={runTest} disabled={!urlValid}>
                Run the test
              </Button>
            </div>
          )}
          {testResult && (
            <div
              data-testid="mcp-test-result"
              className={`animate-reveal rounded-sm border p-3 text-xs ${
                testResult.ok ? "border-success/30 bg-success-subtle text-fg" : "border-danger/30 bg-danger-subtle text-danger"
              }`}
            >
              {testResult.ok ? (
                <div className="flex flex-col gap-1.5">
                  <div className="flex items-center gap-1.5 font-medium text-success">
                    <CheckCircle2 className="size-4" />
                    Connected ({testResult.latencyMs}ms) — {testResult.tools.length} tools discovered
                  </div>
                  {testResult.tools.length > 0 && (
                    <div className="flex flex-wrap gap-1">
                      {testResult.tools.map((t) => (
                        <Badge key={t.name} className="font-mono">
                          {t.name}
                        </Badge>
                      ))}
                    </div>
                  )}
                </div>
              ) : (
                <span>Connection failed: {testResult.error}</span>
              )}
            </div>
          )}
        </>
      )}
      {stepId === "access" && (
          <div className="flex flex-col gap-2.5 rounded-sm border border-line-subtle bg-subtle p-3">
            <Field
              label="Agent access mode"
              htmlFor="cat-mcp-access-mode"
              hint="We recommend selected agents only: no agent can use this server until you allow it."
            >
              <Select
                id="cat-mcp-access-mode"
                data-testid="cat-mcp-access-mode"
                value={accessMode}
                onChange={(e) => setAccessMode(e.target.value as "opt-in" | "all")}
              >
                <option value="opt-in">Selected agents only (opt-in)</option>
                <option value="all">All workspace agents</option>
              </Select>
            </Field>
            {accessMode === "opt-in" && (
              <div className="animate-reveal flex flex-col gap-1.5">
                <span className="text-xs text-fg-muted">
                  Opted-in agents ({allowedAgentIds.length} selected):
                </span>
                {agents.length === 0 ? (
                  <span className="text-xs text-fg-subtle">No agents yet. You can opt agents in when you create them.</span>
                ) : (
                  <div className="flex flex-wrap gap-1.5">
                    {agents.map((a) => {
                      const selected = allowedAgentIds.includes(a.id);
                      const label = a.versions[String(a.latestVersion)]?.metadata?.name || a.id;
                      return (
                        <button
                          key={a.id}
                          type="button"
                          onClick={() =>
                            setAllowedAgentIds((prev) => (selected ? prev.filter((x) => x !== a.id) : [...prev, a.id]))
                          }
                          className={`cursor-pointer rounded-sm border px-2 py-1 text-xs ${
                            selected ? "border-accent bg-accent-subtle text-accent-text" : "border-line bg-surface text-fg-secondary"
                          }`}
                        >
                          {label}
                        </button>
                      );
                    })}
                  </div>
                )}
              </div>
            )}
          </div>
      )}
    </Wizard>
  );
};

const OAuthProviderDialog: React.FC<{ open: boolean; callbackUrl: string; onClose: () => void }> = ({ open, callbackUrl, onClose }) => {
  const register = useRegisterOAuthProvider();
  const templates = useOAuthTemplates();
  const toast = useToast();
  const [name, setName] = useState("");
  const [clientId, setClientId] = useState("");
  const [clientSecret, setClientSecret] = useState("");
  const [authUrl, setAuthUrl] = useState("");
  const [tokenUrl, setTokenUrl] = useState("");
  const [scopes, setScopes] = useState("");
  const [basicAuth, setBasicAuth] = useState(false);
  const [selectedNote, setSelectedNote] = useState("");

  const applyTemplate = (t: { name: string; authUrl: string; tokenUrl: string; defaultScopes: string[]; notes?: string; tokenAuth?: "basic" }) => {
    setName(t.name);
    setAuthUrl(t.authUrl);
    setTokenUrl(t.tokenUrl);
    setScopes((t.defaultScopes ?? []).join(", "));
    setBasicAuth(t.tokenAuth === "basic");
    setSelectedNote(t.notes ?? "");
  };

  const valid = name.trim() && authUrl.trim() && tokenUrl.trim();
  const save = () => {
    register.mutate(
      {
        name: name.trim(),
        clientId: clientId.trim(),
        clientSecret: clientSecret.trim() || undefined,
        authUrl: authUrl.trim(),
        tokenUrl: tokenUrl.trim(),
        scopes: scopes.split(",").map((s) => s.trim()).filter(Boolean),
        tokenAuth: basicAuth ? "basic" : undefined,
      },
      {
        onSuccess: () => {
          toast({ title: `Registered OAuth provider ${name.trim()}`, tone: "success" });
          setName("");
          setClientId("");
          setClientSecret("");
          setAuthUrl("");
          setTokenUrl("");
          setScopes("");
          setBasicAuth(false);
          setSelectedNote("");
          onClose();
        },
        onError: (e) => toast({ title: "Registration failed", description: friendlyMessage(e), tone: "danger" }),
      },
    );
  };

  return (
    <Dialog open={open} onOpenChange={(o) => !o && onClose()}>
      <DialogContent
        title="Register OAuth provider"
        description="End users connect their own accounts through this app."
        footer={
          <>
            <Button onClick={onClose}>Cancel</Button>
            <Button variant="primary" disabled={!valid} loading={register.isPending} onClick={save}>
              Register
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-3">
          {(templates.data ?? []).length > 0 && (
            <div className="flex flex-col gap-1.5" data-testid="oauth-starter-templates">
              <span className="text-xs font-medium text-fg-secondary">Start from a template</span>
              <div className="flex flex-wrap gap-1.5">
                {(templates.data ?? []).map((t) => (
                  <button
                    key={t.name}
                    type="button"
                    data-testid={`oauth-template-${t.name}`}
                    onClick={() => applyTemplate(t)}
                    className="rounded-sm border border-line bg-surface px-2.5 py-1 text-xs text-fg hover:border-accent hover:bg-accent-subtle"
                  >
                    {t.displayName}
                  </button>
                ))}
              </div>
              {selectedNote && <p className="text-[11px] text-fg-muted">{selectedNote}</p>}
            </div>
          )}
          {callbackUrl && (
            <div className="flex flex-col gap-1.5">
              <span className="text-xs font-medium text-fg-secondary">Redirect URL</span>
              <div className="flex items-center gap-2 rounded-sm border border-line bg-subtle px-2.5 py-1.5" data-testid="oauth-callback-url">
                <code className="min-w-0 flex-1 break-all font-mono text-xs text-fg">{callbackUrl}</code>
                <CopyButton value={callbackUrl} label="Copy redirect URL" />
              </div>
              <span className="text-xs text-fg-muted">Add this to the app you create with the provider.</span>
            </div>
          )}
          <div className="grid gap-3 md:grid-cols-2">
            <Field label="Provider name" htmlFor="oauth-name">
              <Input id="oauth-name" value={name} onChange={(e) => setName(e.target.value)} placeholder="linear" />
            </Field>
            <Field label="Client ID" htmlFor="oauth-cid">
              <Input id="oauth-cid" className="font-mono" value={clientId} onChange={(e) => setClientId(e.target.value)} />
            </Field>
          </div>
          <Field label="Client secret" htmlFor="oauth-secret">
            <Input id="oauth-secret" type="password" value={clientSecret} onChange={(e) => setClientSecret(e.target.value)} />
          </Field>
          <Field label="Authorization URL" htmlFor="oauth-auth-url">
            <Input id="oauth-auth-url" className="font-mono" placeholder="https://..." value={authUrl} onChange={(e) => setAuthUrl(e.target.value)} />
          </Field>
          <Field label="Token URL" htmlFor="oauth-token-url">
            <Input id="oauth-token-url" className="font-mono" placeholder="https://..." value={tokenUrl} onChange={(e) => setTokenUrl(e.target.value)} />
          </Field>
          <Field label="Default scopes" htmlFor="oauth-scopes" hint="Comma separated">
            <Input id="oauth-scopes" value={scopes} onChange={(e) => setScopes(e.target.value)} placeholder="read, write" />
          </Field>
          <SwitchRow
            id="oauth-basic"
            label="Send the client secret as HTTP Basic"
            description="Turn this on if the provider doesn't accept the secret in the request body."
            checked={basicAuth}
            onCheckedChange={setBasicAuth}
          />
        </div>
      </DialogContent>
    </Dialog>
  );
};

const WorkspaceSecretDialog: React.FC<{ open: boolean; onClose: () => void }> = ({ open, onClose }) => {
  const store = useStoreSecret();
  const toast = useToast();
  const [name, setName] = useState("");
  const [value, setValue] = useState("");
  const [description, setDescription] = useState("");

  const valid = name.trim().length > 0 && value.length > 0;
  const save = () => {
    store.mutate(
      { name: name.trim(), value, description: description.trim() || undefined },
      {
        onSuccess: () => {
          toast({ title: `Stored encrypted secret ${name.trim()}`, tone: "success" });
          setName("");
          setValue("");
          setDescription("");
          onClose();
        },
        onError: (e) => toast({ title: "Couldn't store secret", description: friendlyMessage(e), tone: "danger" }),
      },
    );
  };

  return (
    <Dialog open={open} onOpenChange={(o) => !o && onClose()}>
      <DialogContent
        title="Add workspace secret"
        description="Stored encrypted with AES-256-GCM. You can't read a value back after saving it."
        data-testid="secret-dialog"
        footer={
          <>
            <Button onClick={onClose}>Cancel</Button>
            <Button variant="primary" disabled={!valid} loading={store.isPending} onClick={save} data-testid="save-secret-btn">
              Store secret
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-3">
          <Field label="Secret reference name" htmlFor="sec-name">
            <Input id="sec-name" data-testid="secret-name-input" className="font-mono" value={name} onChange={(e) => setName(e.target.value)} placeholder="billing-service-token" />
          </Field>
          <Field label="Secret value" htmlFor="sec-val">
            <Input id="sec-val" data-testid="secret-value-input" type="password" value={value} onChange={(e) => setValue(e.target.value)} placeholder="sk-..." />
          </Field>
          <Field label="Description (optional)" htmlFor="sec-desc">
            <Input id="sec-desc" value={description} onChange={(e) => setDescription(e.target.value)} placeholder="Used by internal-billing MCP server" />
          </Field>
        </div>
      </DialogContent>
    </Dialog>
  );
};

/* ============================================================================
 * Tab: Model Providers (Vault-Encrypted BYOK + Zero-Secret LLM Proxy)
 * ========================================================================== */

const OFFICIAL_PROVIDER_ENDPOINTS: Record<string, string> = {
  anthropic: "https://api.anthropic.com",
  openai: "https://api.openai.com/v1",
  pi: "http://127.0.0.1:11434/v1",
  google: "https://generativelanguage.googleapis.com/v1beta/openai",
};

const ModelProvidersTab: React.FC<{
  providers: ModelProviderConfig[];
  zeroSecretProxy: boolean;
  isPending: boolean;
  error?: unknown;
  onRetry: () => void;
  retrying: boolean;
  isAdmin: boolean;
  isDev: boolean;
  onConfigure: (p: ModelProviderConfig) => void;
}> = ({ providers, zeroSecretProxy, isPending, error, onRetry, retrying, isAdmin, isDev, onConfigure }) => {
  const testProvider = useTestModelProvider();
  const toast = useToast();
  const [modelsByProvider, setModelsByProvider] = useState<Record<string, string[]>>({});

  if (isPending) return <Skeleton className="h-56" />;
  if (error) {
    return (
      <Card>
        <ErrorState error={error} what="model providers" onRetry={onRetry} retrying={retrying} />
      </Card>
    );
  }

  return (
    <div className="flex flex-col gap-4" data-testid="model-providers-panel">
      <div className="flex flex-wrap items-center gap-2.5 rounded-md border border-line bg-subtle px-4 py-3 text-xs text-fg-secondary">
        <ShieldCheck className="size-4 shrink-0 text-success" />
        <span className="min-w-0 flex-1">
          <strong className="font-medium text-fg">
            {zeroSecretProxy ? "yaaf keeps your model keys out of the sandbox." : "Your model keys are in the vault."}
          </strong>{" "}
          Keys saved here are encrypted with AES-256-GCM, and yaaf's LLM proxy adds them to model calls. The one exception is a Vertex AI Express Mode key, which goes to the workers of agents that use it.
        </span>
      </div>

      <div className="grid gap-4 md:grid-cols-2">
        {providers.map((p) => {
          const statusTone = p.lastStatus === "healthy" ? "success" : p.lastStatus === "error" ? "danger" : "outline";
          const sourceLabel = p.source === "vault" ? "Key in vault" : p.source === "env" ? "Key from environment" : "Not configured";
          const discovered = modelsByProvider[p.provider] ?? [];
          return (
            <Card key={p.provider} data-testid={`model-provider-card-${p.provider}`}>
              <CardHeader
                title={
                  <span className="flex flex-wrap items-center gap-2">
                    {p.displayName}
                    <HarnessBadge harness={p.harness} />
                  </span>
                }
                description={
                  <span className="font-mono text-xs">{p.baseUrl || OFFICIAL_PROVIDER_ENDPOINTS[p.provider]}</span>
                }
                actions={
                  <Badge tone={statusTone} dot>
                    {p.lastStatus === "healthy"
                      ? `Connected${p.lastLatencyMs ? ` · ${p.lastLatencyMs}ms` : ""}`
                      : p.lastStatus === "error"
                        ? "Error"
                        : "Untested"}
                  </Badge>
                }
              />
              <CardBody className="flex flex-col gap-3 pt-0 text-xs">
                <div className="flex flex-wrap items-center gap-2">
                  <Badge tone="outline">{sourceLabel}</Badge>
                  {p.keyPrefix && <Badge tone="outline" className="font-mono">{p.keyPrefix}</Badge>}
                  {!p.enabled && <Badge>Disabled</Badge>}
                  {p.defaultModel && (
                    <span className="ml-auto font-mono text-fg-muted">default: {p.defaultModel}</span>
                  )}
                </div>

                {p.lastError && (
                  <div className="rounded-sm border border-danger/30 bg-danger-subtle px-2.5 py-1.5 text-danger">
                    {p.lastError}
                  </div>
                )}

                {discovered.length > 0 && (
                  <div className="flex flex-wrap gap-1" data-testid={`model-provider-models-${p.provider}`}>
                    {discovered.slice(0, 6).map((m) => (
                      <Badge key={m} tone="outline" className="font-mono">
                        {m}
                      </Badge>
                    ))}
                  </div>
                )}

                <div className="mt-auto flex flex-wrap items-center justify-between gap-2 pt-1">
                  <span className="text-fg-muted">
                    {p.lastCheckedAt ? `Checked ${relativeTime(p.lastCheckedAt)}` : "Not tested yet"}
                  </span>
                  <div className="flex items-center gap-2">
                    {isDev && (
                      <Button
                        size="sm"
                        variant="secondary"
                        loading={testProvider.isPending && testProvider.variables?.provider === p.provider}
                        data-testid={`test-model-provider-${p.provider}`}
                        onClick={() =>
                          testProvider.mutate(
                            { provider: p.provider },
                            {
                              onSuccess: (res) => {
                                if (res.ok) {
                                  setModelsByProvider((prev) => ({ ...prev, [p.provider]: res.models ?? [] }));
                                  toast({
                                    title: `${p.displayName} connected (${res.latencyMs}ms)`,
                                    description: res.models.length ? `Available: ${res.models.slice(0, 4).join(", ")}` : undefined,
                                    tone: "success",
                                  });
                                } else {
                                  toast({ title: `${p.displayName} check failed`, description: res.error, tone: "danger" });
                                }
                              },
                              onError: (e) => toast({ title: "Test failed", description: friendlyMessage(e), tone: "danger" }),
                            },
                          )
                        }
                      >
                        <RefreshCw /> Test
                      </Button>
                    )}
                    {isAdmin && (
                      <Button
                        size="sm"
                        variant="primary"
                        data-testid={`configure-model-provider-${p.provider}`}
                        onClick={() => onConfigure(p)}
                      >
                        Configure
                      </Button>
                    )}
                  </div>
                </div>
              </CardBody>
            </Card>
          );
        })}
      </div>
    </div>
  );
};

const ModelProviderDialog: React.FC<{ provider: ModelProviderConfig | null; onClose: () => void }> = ({ provider, onClose }) => {
  const update = useUpdateModelProvider();
  const test = useTestModelProvider();
  const toast = useToast();

  const [enabled, setEnabled] = useState(true);
  const [baseUrl, setBaseUrl] = useState("");
  const [defaultModel, setDefaultModel] = useState("");
  const [apiKey, setApiKey] = useState("");
  const [clearApiKey, setClearApiKey] = useState(false);
  const [testResult, setTestResult] = useState<{ ok: boolean; latencyMs: number; models: string[]; error?: string } | null>(null);

  useEffect(() => {
    if (!provider) return;
    setEnabled(provider.enabled);
    setBaseUrl(provider.baseUrl ?? OFFICIAL_PROVIDER_ENDPOINTS[provider.provider] ?? "");
    setDefaultModel(provider.defaultModel ?? "");
    setApiKey("");
    setClearApiKey(false);
    setTestResult(null);
  }, [provider]);

  const official = provider ? OFFICIAL_PROVIDER_ENDPOINTS[provider.provider] : "";

  const runTest = () => {
    if (!provider) return;
    setTestResult(null);
    test.mutate(
      {
        provider: provider.provider,
        override: {
          baseUrl: baseUrl.trim() || undefined,
          apiKey: apiKey.trim() || undefined,
        },
      },
      {
        onSuccess: (res) => setTestResult({ ok: res.ok, latencyMs: res.latencyMs, models: res.models ?? [], error: res.error }),
        onError: (e) => setTestResult({ ok: false, latencyMs: 0, models: [], error: friendlyMessage(e) }),
      },
    );
  };

  const save = () => {
    if (!provider) return;
    update.mutate(
      {
        provider: provider.provider,
        patch: {
          enabled,
          baseUrl: baseUrl.trim() || undefined,
          defaultModel: defaultModel.trim() || undefined,
          apiKey: apiKey.trim() || undefined,
          clearApiKey,
        },
      },
      {
        onSuccess: () => {
          toast({ title: `Saved ${provider.displayName}`, description: "The API key is stored encrypted in the vault.", tone: "success" });
          onClose();
        },
        onError: (e) => toast({ title: "Couldn't save provider", description: friendlyMessage(e), tone: "danger" }),
      },
    );
  };

  return (
    <Dialog open={!!provider} onOpenChange={(o) => !o && onClose()}>
      <DialogContent
        size="lg"
        title={provider ? `Configure ${provider.displayName}` : "Configure model provider"}
        description="The API key is stored encrypted in the vault, and yaaf's LLM proxy adds it to model calls."
        data-testid="model-provider-dialog"
        footer={
          <>
            <Button variant="secondary" loading={test.isPending} onClick={runTest} data-testid="modal-test-model-provider">
              <RefreshCw /> Test connection
            </Button>
            <div className="flex-1" />
            <Button onClick={onClose}>Cancel</Button>
            <Button variant="primary" loading={update.isPending} onClick={save} data-testid="save-model-provider-btn">
              Save provider
            </Button>
          </>
        }
      >
        {provider && (
          <div className="flex flex-col gap-4">
            <div className="rounded-sm border border-line-subtle bg-subtle px-3">
              <SwitchRow
                id="mp-enabled"
                label="Enable this provider"
                description="When on, runs use the endpoint and API key below. When off, yaaf refuses runs that need this provider."
                checked={enabled}
                onCheckedChange={setEnabled}
              />
            </div>

            <Field
              label="API Base URL"
              htmlFor="mp-base-url"
              hint={
                official ? (
                  <span className="flex items-center gap-2">
                    Official endpoint: <code className="font-mono">{official}</code>
                    <button
                      type="button"
                      onClick={() => setBaseUrl(official)}
                      className="cursor-pointer text-accent-text hover:underline"
                    >
                      Reset to official
                    </button>
                  </span>
                ) : undefined
              }
            >
              <Input
                id="mp-base-url"
                data-testid="mp-base-url-input"
                className="font-mono"
                value={baseUrl}
                onChange={(e) => setBaseUrl(e.target.value)}
                placeholder={official}
              />
            </Field>

            <div className="grid gap-4 md:grid-cols-2">
              <Field
                label="API Key (write-only)"
                htmlFor="mp-api-key"
                hint={
                  provider.hasApiKey && !clearApiKey
                    ? `Stored key ${provider.keyPrefix || "••••"}. Leave blank to keep it.`
                    : "Stored encrypted. Never sent to the browser or to workers."
                }
              >
                <Input
                  id="mp-api-key"
                  data-testid="mp-api-key-input"
                  type="password"
                  autoComplete="off"
                  value={apiKey}
                  onChange={(e) => {
                    setApiKey(e.target.value);
                    if (e.target.value) setClearApiKey(false);
                  }}
                  placeholder={provider.hasApiKey ? "Leave blank to keep stored key" : "sk-..."}
                />
              </Field>
              <Field label="Default model" htmlFor="mp-default-model">
                <Input
                  id="mp-default-model"
                  className="font-mono"
                  value={defaultModel}
                  onChange={(e) => setDefaultModel(e.target.value)}
                />
              </Field>
            </div>

            {provider.hasApiKey && (
              <div className="flex items-center justify-between rounded-sm border border-line-subtle bg-subtle px-3 py-2 text-xs">
                <span className="text-fg-secondary">
                  Vault key stored: <code className="font-mono text-fg">{provider.keyPrefix}</code>
                </span>
                <Button
                  size="sm"
                  variant={clearApiKey ? "danger" : "ghost"}
                  onClick={() => setClearApiKey((c) => !c)}
                >
                  {clearApiKey ? "Cleared when you save" : "Clear stored key"}
                </Button>
              </div>
            )}

            {testResult && (
              <div
                data-testid="mp-test-result"
                className={`animate-reveal rounded-sm border p-3 text-xs ${
                  testResult.ok ? "border-success/30 bg-success-subtle text-fg" : "border-danger/30 bg-danger-subtle text-danger"
                }`}
              >
                {testResult.ok ? (
                  <div className="flex flex-col gap-1.5">
                    <div className="flex items-center gap-1.5 font-medium text-success">
                      <CheckCircle2 className="size-4" />
                      Connected ({testResult.latencyMs}ms) — {testResult.models.length} models returned
                    </div>
                    {testResult.models.length > 0 && (
                      <div className="flex flex-wrap gap-1">
                        {testResult.models.slice(0, 8).map((m) => (
                          <Badge key={m} className="font-mono">
                            {m}
                          </Badge>
                        ))}
                      </div>
                    )}
                  </div>
                ) : (
                  <span>Connection failed: {testResult.error}</span>
                )}
              </div>
            )}
          </div>
        )}
      </DialogContent>
    </Dialog>
  );
};
