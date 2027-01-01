import React, { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState } from "react";
import { useNavigate } from "@tanstack/react-router";
import type { AgentSpec, HarnessName, MCPServerRecord, MCPServerSpec, ToolPolicyAction, ToolPolicyRule } from "@yaaf-ai/react";
import { Bot, Boxes, CalendarClock, GitPullRequest, Headphones, LifeBuoy, MessagesSquare, Plug, Server, Shield, Sparkles, Truck, Users } from "lucide-react";
import { useBundleTemplates, useCreateAgent, useCreateMCPServer, useGrantMCPServerAccess, useMCPServers, useTestMCPServer, useToolGovernance, useWorkspace } from "../api/hooks";
import { friendlyMessage } from "../lib/errors";
import { useCan } from "../auth";
import { PolicyActionBadge, ToolPolicyEditor } from "../components/app/ToolPolicyEditor";
import { Badge, Button, Card, CardBody, CardHeader, Checkbox, Combobox, Field, Input, KeyValue, Select, Textarea, Wizard, cn, useToast } from "../ui";
import { useWizardClose } from "../lib/useWizardClose";
import { HARNESS_DEFAULT_MODEL } from "../lib/format";
import { ClusterSelect } from "../components/app/ClusterSelect";
import { ProviderSetupNotice, useHarnessOptions } from "../components/app/ProviderSetup";

type TemplateId = string;

const BLANK = { id: "blank", title: "Blank agent", description: "Instructions, a model and built-in memory. No MCP servers.", icon: <Bot /> };

/** Opens the setup assistant, which sets up agents from a conversation. */
const ASSISTANT = {
  id: "assistant",
  title: "Describe what you need",
  description: "Talk to the setup assistant. It writes the agents, tool rules and schedules, and asks before it creates them.",
  icon: <Sparkles />,
};

/** Icons for the templates that come with yaaf. Another template gets the plain one. */
const TEMPLATE_ICONS: Record<string, React.ReactNode> = {
  "support-assistant": <Headphones />,
  "customer-support": <LifeBuoy />,
  "hr-ops": <Users />,
  "it-ops": <Server />,
  "field-ops": <Truck />,
  "software-factory": <GitPullRequest />,
  "ops-copilot": <MessagesSquare />,
  "scheduled-reporter": <CalendarClock />,
};

/** Long enough for any real name, short enough for the header and the agents table. */
const MAX_NAME = 80;

function buildSpec(opts: {
  name: string;
  description: string;
  harness: HarnessName;
  model: string;
  clusterId: string;
  selectedServers: MCPServerRecord[];
  toolRules: ToolPolicyRule[];
  defaultAction: ToolPolicyAction;
}): AgentSpec {
  const { name, description, harness, model, clusterId, selectedServers, toolRules, defaultAction } = opts;
  const mcpServers: MCPServerSpec[] = selectedServers.map((s) => ({
    id: s.id,
    name: s.name,
    transport: s.transport || "streamable-http",
    url: s.url,
    auth: structuredClone(s.auth),
  }));

  const base: AgentSpec = {
    metadata: { name, description },
    instructions: { system: `You are ${name}, a helpful assistant.` },
    // Unset means the built-in cluster.
    runtime: { harness, model, ...(clusterId === "local" ? {} : { clusterId }) },
    tools: {
      mcpServers,
      builtIn: { memory: true, workspace: { enabled: true, persistence: "thread" } },
    },
    policies: {
      approvals: { requireApprovalFor: [] },
      toolRules,
      defaultAction,
    },
    channels: { web: true },
  };
  return base;
}

const Ctx = createContext<(() => void) | null>(null);

/** Opens the "New agent" wizard from anywhere (Agents page, Home, command palette). */
export function useNewAgent(): () => void {
  const open = useContext(Ctx);
  if (!open) throw new Error("useNewAgent must be used inside <NewAgentProvider>");
  return open;
}

export const NewAgentProvider: React.FC<{ children: React.ReactNode }> = ({ children }) => {
  const navigate = useNavigate();
  const open = useCallback(() => void navigate({ to: "/agents/new" }), [navigate]);
  return <Ctx.Provider value={open}>{children}</Ctx.Provider>;
};

const STEPS = [
  { id: "template", title: "Start from", hint: "A template or a blank agent" },
  { id: "basics", title: "Basics", hint: "Name, harness and model" },
  { id: "tools", title: "MCP servers", hint: "Which tools it can reach" },
  { id: "policies", title: "Tool policies", hint: "Allow, warn, approve or block" },
  { id: "review", title: "Review", hint: "Check and create" },
];

const DESCRIPTIONS: Record<string, string> = {
  template: "A blank agent goes through these steps. A template sets up its agents, tool servers and schedules from a few answers. You can change everything later.",
  basics: "The harness is the agent runtime; the model is what it calls. Both can change per version. The steps after this one are optional, so you can create the agent from here.",
  tools: "New agents reach no MCP server until you opt them in here or in the agent's settings.",
  policies: "Rules run on every tool call. Workspace rules apply first, then these.",
  review: "Version 1 deploys to dev. End users and channels use prod, so promote it when it's ready.",
};

/** Full-page "New agent" wizard at /agents/new. */
export const NewAgentPage: React.FC = () => {
  const ws = useWorkspace();
  const can = useCan();
  const isAdmin = can("admin");
  const mcpCatalog = useMCPServers();
  const wsGov = useToolGovernance();
  const create = useCreateAgent();
  const grantMCP = useGrantMCPServerAccess();
  const navigate = useNavigate();
  const toast = useToast();

  const [template, setTemplate] = useState<TemplateId>("blank");
  const [name, setName] = useState("");
  const [description, setDescription] = useState("");
  const [harness, setHarness] = useState<HarnessName>((ws.data?.defaultHarness as HarnessName) || "claude-agent-sdk");
  const [model, setModel] = useState(ws.data?.defaultModel || HARNESS_DEFAULT_MODEL[harness]);
  // On a direct visit the workspace may load after mount: apply its defaults
  // once, unless the harness, model or "Use demo" was already picked by hand.
  const harnessTouched = useRef(false);
  const [clusterId, setClusterId] = useState(ws.data?.defaultClusterId || "local");
  const clusterTouched = useRef(false);
  const harnessOpts = useHarnessOptions(clusterId);
  const seeded = useRef(Boolean(ws.data));
  useEffect(() => {
    if (seeded.current || !ws.data) return;
    seeded.current = true;
    if (!clusterTouched.current) setClusterId(ws.data.defaultClusterId || "local");
  }, [ws.data]);
  // The agent starts on the workspace's harness and model. Without a key for that harness
  // the first message would fail, so it starts on a harness that has a key instead, or on
  // the demo harness, which needs none. This chooses again whenever the workspace, the
  // cluster or the keys change, until a harness or model is picked by hand.
  const [startedOnDemo, setStartedOnDemo] = useState(false);
  const readiness = harnessOpts.harnesses.map((h) => `${h}:${harnessOpts.ready(h)}`).join(",");
  useEffect(() => {
    if (harnessTouched.current || ws.isPending) return;
    let pick = (ws.data?.defaultHarness as HarnessName) || "claude-agent-sdk";
    let pickModel = ws.data?.defaultModel || HARNESS_DEFAULT_MODEL[pick];
    // The workspace's own choice applies even if the list of harnesses never loads. On a
    // cluster of their own the keys are set there, and the notice below says so.
    if (harnessOpts.loaded && !harnessOpts.remote && pick !== "demo" && harnessOpts.ready(pick) === false) {
      const withKey = harnessOpts.harnesses.find((h) => !harnessOpts.entry(h)?.keyless && harnessOpts.ready(h));
      const other = withKey ?? (harnessOpts.harnesses.includes("demo") ? "demo" : undefined);
      if (other) {
        pick = other as HarnessName;
        pickModel = harnessOpts.defaultModel(other) || other;
      }
    }
    setHarness(pick);
    setModel(pickModel);
    setStartedOnDemo(pick === "demo" && ws.data?.defaultHarness !== "demo");
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [ws.isPending, ws.data?.defaultHarness, ws.data?.defaultModel, harnessOpts.loaded, harnessOpts.remote, readiness]);
  // A server connected in another tab shows up when this one is looked at again.
  useEffect(() => {
    const refresh = () => void mcpCatalog.refetch();
    window.addEventListener("focus", refresh);
    return () => window.removeEventListener("focus", refresh);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);
  const [selectedMcpIds, setSelectedMcpIds] = useState<string[]>([]);
  const [toolRules, setToolRules] = useState<ToolPolicyRule[]>([]);
  const [defaultAction, setDefaultAction] = useState<ToolPolicyAction>("allow");

  const enabledServers = useMemo(() => (mcpCatalog.data ?? []).filter((s) => s.enabled), [mcpCatalog.data]);
  const selectedServers = useMemo(
    () => enabledServers.filter((s) => selectedMcpIds.includes(s.id)),
    [enabledServers, selectedMcpIds],
  );
  const discoveredSuggestions = useMemo(() => {
    const out: string[] = [];
    for (const s of selectedServers) {
      for (const t of s.discoveredTools ?? []) {
        out.push(`${s.name}:${t.name}`);
      }
    }
    return out;
  }, [selectedServers]);

  // The templates that come with the server set up one or more agents with their tool
  // servers and schedules, on a page of their own.
  const bundleTemplates = useBundleTemplates();
  const TEMPLATES = useMemo(
    () => [
      BLANK,
      ...(bundleTemplates.data ?? []).map((b) => ({
        id: b.name,
        title: b.title ?? b.name,
        description: b.description ?? "",
        icon: TEMPLATE_ICONS[b.name] ?? <Boxes />,
      })),
      ASSISTANT,
    ],
    [bundleTemplates.data],
  );
  const selectTemplate = (next: TemplateId) => setTemplate(next);

  // Connect a server that needs no sign-in without leaving the wizard.
  const createMCP = useCreateMCPServer();
  const testMCP = useTestMCPServer();
  const [addingServer, setAddingServer] = useState(false);
  const [serverName, setServerName] = useState("");
  const [serverUrl, setServerUrl] = useState("");
  const [serverError, setServerError] = useState("");
  const serverNameOk = /^[a-z0-9][a-z0-9-_]*$/i.test(serverName.trim());
  const serverUrlOk = /^https?:\/\/\S+$/.test(serverUrl.trim());
  const serverBusy = testMCP.isPending || createMCP.isPending;
  // A server that was typed in but not added would be left out of the agent without a word.
  const serverTyped = addingServer && Boolean(serverName.trim() || serverUrl.trim());
  const addServer = async () => {
    if (!serverNameOk || !serverUrlOk || serverBusy) return;
    setServerError("");
    const auth: MCPServerSpec["auth"] = { type: "none" };
    let saving = false;
    try {
      const test = await testMCP.mutateAsync({ url: serverUrl.trim(), auth });
      if (!test.ok) {
        setServerError(`Couldn't reach the server: ${test.error || "it didn't answer."}`);
        return;
      }
      saving = true;
      const rec = await createMCP.mutateAsync({
        name: serverName.trim(),
        url: serverUrl.trim(),
        transport: "streamable-http",
        auth,
        accessMode: "opt-in",
        allowedAgentIds: [],
        enabled: true,
        discover: true,
      });
      setSelectedMcpIds((prev) => Array.from(new Set([...prev, rec.id])));
      setServerName("");
      setServerUrl("");
      setAddingServer(false);
      toast({
        title: `Connected ${rec.name}`,
        description: `${test.tools.length} tool${test.tools.length === 1 ? "" : "s"} found. It is ticked for this agent.`,
        tone: "success",
      });
    } catch (err) {
      setServerError(`${saving ? "Couldn't save the server" : "Couldn't reach the server"}: ${friendlyMessage(err)}`);
    }
  };

  const toggleMcp = (id: string, checked: boolean) => {
    setSelectedMcpIds((prev) => (checked ? Array.from(new Set([...prev, id])) : prev.filter((x) => x !== id)));
  };

  const agentName = name.trim();
  const nameError = agentName.length > MAX_NAME ? `Use at most ${MAX_NAME} characters.` : "";

  const close = useWizardClose("/agents");
  const [step, setStep] = useState(0);
  const [visited, setVisited] = useState<number[]>([0]);

  const nameValid = Boolean(agentName) && !nameError;
  const canContinue = step === 1 ? nameValid : step === STEPS.length - 1 ? nameValid : true;
  // Once it has a valid name every step is optional, so any step (Review included) can be opened.
  const reachable = nameValid ? STEPS.length - 1 : Math.min(Math.max(...visited, step), 1);
  const goTo = (i: number) => {
    // The form to add a server lives on one step. A server that is typed in or being added
    // keeps the wizard there, where the note says why. Otherwise opening another step closes it.
    if (serverTyped || serverBusy) return;
    if (step === 0 && i > 0 && template === ASSISTANT.id) {
      void navigate({ to: "/agents/assistant" });
      return;
    }
    if (step === 0 && i > 0 && template !== "blank") {
      void navigate({ to: "/agents/templates/$name", params: { name: template } });
      return;
    }
    setAddingServer(false);
    setStep(i);
    setVisited((v) => (v.includes(i) ? v : [...v, i]));
  };
  const dirty = Boolean(name || description || selectedMcpIds.length || toolRules.length || template !== "blank");

  const finish = async () => {
    // A server that is still being added would be saved without this agent.
    if (!nameValid || serverBusy) return;
    try {
      const rec = await create.mutateAsync(
        buildSpec({
          name: agentName,
          description,
          harness,
          model,
          clusterId,
          selectedServers,
          toolRules,
          defaultAction,
        }),
      );
      // Opt the new agent into any selected opt-in MCP servers when created by an admin.
      if (isAdmin) {
        for (const s of selectedServers) {
          if (s.accessMode !== "all") {
            await grantMCP.mutateAsync({ id: s.id, agentId: rec.id }).catch(() => undefined);
          }
        }
      }
      toast({ title: `Created ${agentName}`, description: "Version 1 is live in dev. Promote it to prod when it is ready.", tone: "success" });
      void navigate({ to: "/agents/$agentId/build", params: { agentId: rec.id }, replace: true });
    } catch (err) {
      toast({ title: "Couldn't create agent", description: String((err as Error).message), tone: "danger" });
    }
  };

  const templateTitle = TEMPLATES.find((t) => t.id === template)?.title ?? template;
  const summary: [React.ReactNode, React.ReactNode][] = [
    ["Template", templateTitle],
    ["Name", agentName || <span className="text-fg-muted">Not set</span>],
    ["Harness", harnessOpts.label(harness)],
    ["Model", <span className="font-mono">{model}</span>],
    ["Cluster", clusterId === "local" ? "Built-in" : (harnessOpts.cluster?.name ?? clusterId)],
    ["MCP servers", selectedServers.length ? selectedServers.map((s) => s.name).join(", ") : "None"],
    ["Tool rules", `${toolRules.length} rule${toolRules.length === 1 ? "" : "s"}, unmatched: ${defaultAction}`],
  ];

  return (
    <Wizard
      title="New agent"
      steps={STEPS}
      step={step}
      onStepChange={goTo}
      reachable={reachable}
      completed={visited.filter((i) => i !== 1 || nameValid)}
      allowed={can("developer")}
      deniedMessage="Creating agents needs the Developer role."
      canContinue={canContinue && !serverBusy && !serverTyped}
      onClose={close}
      dirty={dirty}
      finishLabel="Create agent"
      onFinish={() => void finish()}
      finishing={create.isPending || grantMCP.isPending}
      actions={
        step >= 1 && step < STEPS.length - 1 ? (
          <Button
            variant="secondary"
            onClick={() => void finish()}
            disabled={!nameValid || !can("developer") || serverBusy || serverTyped}
            loading={create.isPending || grantMCP.isPending}
            data-testid="create-agent-quick"
          >
            Create agent
          </Button>
        ) : undefined
      }
      finishTestId="create-agent-confirm"
      description={DESCRIPTIONS[STEPS[step].id]}
      data-testid="new-agent-wizard"
      aside={
        step < STEPS.length - 1 ? (
          <Card>
            <CardHeader title="Summary" />
            <CardBody>
              <KeyValue items={summary} />
            </CardBody>
          </Card>
        ) : undefined
      }
    >
      {step === 0 && (
          <fieldset className="grid gap-3 sm:grid-cols-3" data-testid="new-agent-templates">
            <legend className="sr-only">Template</legend>
            {TEMPLATES.map((t) => (
              <label
                key={t.id}
                data-testid={`new-agent-template-${t.id}`}
                className={cn(
                  "flex cursor-pointer flex-col gap-2 rounded-lg border p-4 transition-colors",
                  template === t.id ? "border-accent bg-accent-subtle" : "border-line hover:border-line-strong",
                )}
              >
                <input
                  type="radio"
                  name="template"
                  value={t.id}
                  checked={template === t.id}
                  onChange={() => selectTemplate(t.id)}
                  className="sr-only"
                />
                <span className="text-fg-secondary [&_svg]:size-4">{t.icon}</span>
                <span className="text-[13px] font-medium text-fg">{t.title}</span>
                <span className="text-xs text-fg-muted">{t.description}</span>
              </label>
            ))}
          </fieldset>
      )}
      {step === 1 && (
        <>
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label="Name" htmlFor="new-agent-name" error={nameError}>
              <Input
                id="new-agent-name"
                data-testid="new-agent-name"
                autoFocus
                value={name}
                placeholder="Support copilot"
                onChange={(e) => setName(e.target.value)}
                aria-invalid={Boolean(nameError) || undefined}
              />
            </Field>
            <Field label="Harness" htmlFor="new-agent-harness">
              <Select
                id="new-agent-harness"
                value={harness}
                onChange={(e) => {
                  const h = e.target.value as HarnessName;
                  harnessTouched.current = true;
                  setHarness(h);
                  setModel(harnessOpts.defaultModel(h));
                }}
              >
                {harnessOpts.harnesses.map((v) => (
                  <option key={v} value={v}>
                    {harnessOpts.label(v)}
                    {harnessOpts.ready(v) === false ? " (no API key)" : ""}
                  </option>
                ))}
              </Select>
            </Field>
            <Field label="Description" htmlFor="new-agent-desc">
              <Textarea
                id="new-agent-desc"
                rows={2}
                className="min-h-0"
                value={description}
                placeholder="What does this agent own?"
                onChange={(e) => setDescription(e.target.value)}
              />
            </Field>
            <Field label="Model" htmlFor="new-agent-model">
              <Combobox
                id="new-agent-model"
                value={model}
                onChange={(m) => {
                  harnessTouched.current = true;
                  setModel(m);
                }}
                options={harnessOpts.models(harness).map((m) => ({ value: m }))}
                allowCustom
                mono
              />
            </Field>
            <Field label="Cluster" htmlFor="new-agent-cluster" hint="Where its runs execute.">
              <ClusterSelect
                id="new-agent-cluster"
                data-testid="new-agent-cluster"
                value={clusterId}
                onChange={(id) => {
                  clusterTouched.current = true;
                  setClusterId(id);
                }}
              />
            </Field>
          </div>
          {startedOnDemo && harness === "demo" && !harnessOpts.remote && harnessOpts.anyProviderReady === false && (
            <p className="text-xs text-fg-muted" role="status" data-testid="new-agent-demo-note">
              No model key is saved yet, so this agent starts on the demo harness, which replies with scripted text. Pick another harness
              here once you have a key, or change it later on the Build tab.
            </p>
          )}
          <ProviderSetupNotice
            harness={harness}
            clusterId={clusterId}
            onUseDemo={() => {
              harnessTouched.current = true;
              setHarness("demo");
              setModel("demo");
            }}
          />
        </>
      )}
      {step === 2 && (
          <section className="flex flex-col gap-2" data-testid="new-agent-mcp-section">
            <div className="flex items-center justify-between gap-2">
              <span className="flex items-center gap-1.5 text-xs font-semibold text-fg">
                <Plug className="size-3.5 text-fg-muted" />
                MCP server access (opt-in)
              </span>
              <span className="text-[11px] text-fg-muted">New agents can't use MCP servers until you opt them in</span>
            </div>
            {enabledServers.length === 0 ? (
              <div
                className="flex flex-wrap items-center justify-between gap-2 rounded-sm border border-dashed border-line px-3 py-3 text-xs text-fg-muted"
                data-testid="new-agent-mcp-empty"
              >
                <span>
                  {isAdmin
                    ? "This workspace has no MCP servers yet. Add one below, or skip this step and add tools later."
                    : "This workspace has no MCP servers yet. Ask an admin to connect one, or skip this step and add tools later."}
                </span>
              </div>
            ) : (
              <ul className="flex flex-col divide-y divide-line-subtle rounded-sm border border-line bg-surface">
                {enabledServers.map((s) => {
                  const checked = selectedMcpIds.includes(s.id);
                  const requiresAdminOptIn = s.accessMode !== "all" && !isAdmin;
                  return (
                    <li key={s.id} className="flex items-center gap-3 px-3 py-2 text-xs">
                      <Checkbox
                        id={`new-agent-mcp-${s.id}`}
                        data-testid={`new-agent-mcp-${s.name}`}
                        checked={checked}
                        disabled={requiresAdminOptIn}
                        onCheckedChange={(v) => toggleMcp(s.id, v === true)}
                      />
                      <label
                        htmlFor={`new-agent-mcp-${s.id}`}
                        className={cn("flex min-w-0 flex-1 flex-col", requiresAdminOptIn ? "cursor-not-allowed opacity-60" : "cursor-pointer")}
                      >
                        <span className="flex flex-wrap items-center gap-1.5 font-mono font-medium text-fg">
                          {s.name}
                          <Badge tone="outline">
                            {s.accessMode === "all" ? "All agents" : "Opt-in"}
                          </Badge>
                          {requiresAdminOptIn && <Badge tone="warning">Needs an admin to opt in</Badge>}
                        </span>
                        <span className="truncate text-[11px] text-fg-muted">
                          {s.description || s.url}
                          {s.discoveredTools?.length ? ` · ${s.discoveredTools.length} tools` : ""}
                        </span>
                      </label>
                    </li>
                  );
                })}
              </ul>
            )}
            {isAdmin && !addingServer && (
              <div className="flex flex-wrap items-center gap-3 text-xs">
                <Button size="sm" variant="secondary" onClick={() => setAddingServer(true)} data-testid="new-agent-add-mcp">
                  Add an MCP server
                </Button>
                <a
                  href="/integrations/mcp/new"
                  target="_blank"
                  rel="noreferrer"
                  className="text-accent hover:underline"
                  data-testid="new-agent-connect-mcp"
                >
                  Full setup in a new tab
                </a>
              </div>
            )}
            {isAdmin && addingServer && (
              <div
                className="flex flex-col gap-3 rounded-sm border border-line bg-surface p-3"
                data-testid="new-agent-add-mcp-form"
                onKeyDown={(e) => {
                  // Enter in a field adds the server instead of moving the wizard on. On a
                  // button or a link it does what that button or link does.
                  if (e.key === "Enter" && (e.target as HTMLElement).tagName === "INPUT") {
                    e.preventDefault();
                    void addServer();
                  }
                }}
              >
                <div className="grid gap-3 sm:grid-cols-[1fr_2fr]">
                  <Field label="Name" htmlFor="new-agent-mcp-name" hint="Tools appear as name:tool.">
                    <Input
                      id="new-agent-mcp-name"
                      data-testid="new-agent-mcp-name"
                      value={serverName}
                      onChange={(e) => setServerName(e.target.value)}
                      placeholder="orders"
                      className="font-mono"
                    />
                  </Field>
                  <Field label="URL" htmlFor="new-agent-mcp-url" hint="A remote MCP server that speaks Streamable HTTP.">
                    <Input
                      id="new-agent-mcp-url"
                      data-testid="new-agent-mcp-url"
                      value={serverUrl}
                      onChange={(e) => setServerUrl(e.target.value)}
                      placeholder="https://api.example.com/mcp"
                      className="font-mono"
                    />
                  </Field>
                </div>
                {serverError && (
                  <p role="alert" className="text-xs text-danger" data-testid="new-agent-mcp-error">
                    {serverError}
                  </p>
                )}
                <p className="text-[11px] text-fg-muted">
                  This works for a server that needs no sign-in. For OAuth or a shared token, use the{" "}
                  <a href="/integrations/mcp/new" target="_blank" rel="noreferrer" className="text-accent hover:underline" data-testid="new-agent-connect-mcp">
                    full setup
                  </a>
                  . The server is saved to the workspace and stays off for other agents.
                </p>
                {serverTyped && !serverBusy && (
                  <p className="text-[11px] text-fg-muted" data-testid="new-agent-mcp-pending">
                    This server isn't added yet. Add it or cancel before you create the agent.
                  </p>
                )}
                <div className="flex items-center gap-2">
                  <Button
                    size="sm"
                    variant="primary"
                    onClick={() => void addServer()}
                    disabled={!serverNameOk || !serverUrlOk}
                    loading={serverBusy}
                    data-testid="new-agent-mcp-add"
                  >
                    Test and add
                  </Button>
                  <Button size="sm" variant="ghost" onClick={() => setAddingServer(false)} disabled={serverBusy}>
                    Cancel
                  </Button>
                </div>
              </div>
            )}
          </section>
      )}
      {step === 3 && (
          <section className="flex flex-col gap-3" data-testid="new-agent-policies-section">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span className="flex items-center gap-1.5 text-xs font-semibold text-fg">
                <Shield className="size-3.5 text-fg-muted" />
                Tool rules (allow, warn, approve or block)
              </span>
              <Select
                aria-label="Default tool action"
                data-testid="new-agent-default-action"
                className="w-52"
                value={defaultAction}
                onChange={(e) => setDefaultAction(e.target.value as ToolPolicyAction)}
              >
                <option value="allow">Allow unmatched tools</option>
                <option value="warn">Warn on unmatched tools</option>
                <option value="approve">Ask for approval on unmatched tools</option>
                <option value="block">Block unmatched tools</option>
              </Select>
            </div>

            {(wsGov.data?.rules?.length ?? 0) > 0 && (
              <div className="flex flex-wrap items-center gap-1.5 rounded-sm border border-line-subtle bg-subtle px-2.5 py-2 text-xs">
                <span className="text-fg-muted">Workspace rules:</span>
                {wsGov.data!.rules
                  .filter((r) => r.enabled !== false)
                  .map((r, i) => (
                    <span key={r.id ?? i} className="inline-flex items-center gap-1 rounded-xs border border-line bg-surface px-1.5 py-0.5">
                      <PolicyActionBadge action={r.action} />
                      <span className="font-mono text-[11px] text-fg">{r.pattern}</span>
                    </span>
                  ))}
              </div>
            )}

            <ToolPolicyEditor
              rules={toolRules}
              scope="agent"
              suggestions={discoveredSuggestions}
              testIdPrefix="new-agent-policy"
              onChange={setToolRules}
            />
          </section>
      )}
      {step === 4 && (
        <Card data-testid="new-agent-review">
          <CardBody>
            <KeyValue items={summary} />
          </CardBody>
        </Card>
      )}
    </Wizard>
  );
};
