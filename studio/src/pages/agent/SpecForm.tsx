import React, { useEffect, useMemo, useState } from "react";
import { Link } from "@tanstack/react-router";
import type { AgentSpec, GitRepository, HarnessName, MCPServerRecord, MCPServerSpec, ToolPolicyRule } from "@yaaf-ai/react";
import { Plug, Plus, Shield, Trash2, X } from "lucide-react";
import { activeSpecOf, useAgents, useClusters, useCollections, useGrantMCPServerAccess, useMCPServers, useSandboxEnvironments, useToolGovernance } from "../../api/hooks";
import { useCan } from "../../auth";
import { PolicyActionBadge, ToolPolicyEditor } from "../../components/app/ToolPolicyEditor";
import {
  Badge,
  Button,
  Card,
  CardBody,
  CardHeader,
  CodeEditor,
  ComboboxInput,
  Dialog,
  DialogContent,
  EmptyState,
  Field,
  IconButton,
  Input,
  Select,
  SwitchRow,
  Textarea,
  cn,
} from "../../ui";
import { HARNESS_DEFAULT_MODEL, HARNESS_LABEL } from "../../lib/format";
import { HARNESSES, normalizeSpec, repositoryIsReadOnly } from "../../lib/spec";
import { ProviderSetupNotice, useHarnessOptions } from "../../components/app/ProviderSetup";

const MAX_COLLECTIONS = 20;

interface Props {
  spec: AgentSpec;
  onChange: (s: AgentSpec) => void;
}

/**
 * Structured editor for an agent spec. Read-only for viewers.
 * The spec is normalized first, so a partial spec (e.g. hand-edited JSON with a section
 * missing) renders with defaults instead of crashing.
 */
export const SpecForm: React.FC<Props> = ({ spec: rawSpec, onChange }) => {
  const can = useCan();
  const ro = !can("developer");
  const clusters = useClusters();
  const sandboxes = useSandboxEnvironments();
  const mcpCatalog = useMCPServers();
  const wsGov = useToolGovernance();
  const allAgents = useAgents();
  const collections = useCollections();
  const spec = useMemo(() => normalizeSpec(rawSpec), [rawSpec]);
  const set = (fn: (d: AgentSpec) => void) => {
    const next = structuredClone(spec);
    fn(next);
    onChange(next);
  };
  const setWebHosts = (hosts: string[]) =>
    set((d) => void (d.tools.builtIn.webFetch = { enabled: true, allowedHosts: hosts.length > 0 ? hosts : undefined }));
  const knowledge = spec.tools.builtIn?.knowledge ?? [];
  const setKnowledge = (ids: string[]) => set((d) => void (d.tools.builtIn.knowledge = ids.length > 0 ? ids : undefined));
  const moreCollections = (collections.data?.collections ?? []).filter((c) => !knowledge.includes(c.id));
  const delegatableAgents = useMemo(
    () => (allAgents.data ?? []).filter((a) => !a.archived && a.id !== spec.metadata.id),
    [allAgents.data, spec.metadata.id],
  );
  const selectedDelegates = spec.tools.builtIn?.delegateAgents ?? [];
  const toggleDelegate = (targetId: string) => {
    set((d) => {
      const cur = new Set(d.tools.builtIn.delegateAgents ?? []);
      if (cur.has(targetId)) cur.delete(targetId);
      else cur.add(targetId);
      const next = Array.from(cur);
      d.tools.builtIn.delegateAgents = next.length > 0 ? next : undefined;
    });
  };
  const sandbox = spec.runtime.sandboxEnvironment ?? "";
  const sandboxKnown = sandboxes.data?.sandboxEnvironments.find((e) => e.id === sandbox || e.name.toLowerCase() === sandbox.toLowerCase());
  const harness = spec.runtime.harness;
  // The workers of these harnesses only run in yaaf's own image.
  const ownImageOnly = harness === "google-adk" || harness === "antigravity-sdk";
  const harnessOpts = useHarnessOptions(spec.runtime.clusterId);
  const modelOptions = harnessOpts
    .models(harness)
    .map((m) => ({ value: m, hint: m === harnessOpts.defaultModel(harness) ? "default" : undefined }));
  const discoveredToolSuggestions = useMemo(() => {
    const attachedNames = new Set((spec.tools.mcpServers ?? []).map((s) => s.name.toLowerCase()));
    const out: string[] = [];
    for (const cat of mcpCatalog.data ?? []) {
      if (attachedNames.size === 0 || attachedNames.has(cat.name.toLowerCase())) {
        for (const t of cat.discoveredTools ?? []) {
          out.push(`${cat.name}:${t.name}`);
        }
      }
    }
    return out;
  }, [mcpCatalog.data, spec.tools.mcpServers]);

  return (
    <fieldset disabled={ro} className="flex min-w-0 flex-col gap-5">
      <Card id="section-general">
        <CardHeader title="General" description="How this agent appears in Studio, the API and channels." />
        <CardBody className="grid gap-4 md:grid-cols-2">
          <Field label="Name" htmlFor="spec-name-input">
            <Input
              id="spec-name-input"
              data-testid="spec-name-input"
              value={spec.metadata.name ?? ""}
              onChange={(e) => set((d) => void (d.metadata.name = e.target.value))}
            />
          </Field>
          <Field label="Description" htmlFor="spec-desc-input">
            <Input
              id="spec-desc-input"
              data-testid="spec-desc-input"
              value={spec.metadata.description ?? ""}
              placeholder="What does this agent do?"
              onChange={(e) => set((d) => void (d.metadata.description = e.target.value))}
            />
          </Field>
        </CardBody>
      </Card>

      <Card id="section-model">
        <CardHeader
          title="Harness & model"
          description="Switch harness at any time. Threads, memory and tools carry over."
        />
        <CardBody className="grid gap-4 md:grid-cols-2">
          <Field label="Harness" htmlFor="harness-select">
            <Select
              id="harness-select"
              data-testid="harness-select"
              value={harness}
              onChange={(e) =>
                set((d) => {
                  const h = e.target.value as HarnessName;
                  d.runtime.harness = h;
                  d.runtime.model = harnessOpts.defaultModel(h);
                  if (!canBeLongRunning(h)) delete d.runtime.longRunning;
                  if (h === "demo") {
                    delete d.runtime.sandboxEnvironment;
                    delete d.runtime.repositories;
                  }
                  d.runtime.providerBaseUrl = "";
                })
              }
            >
              {HARNESSES.map((h) => (
                <option key={h} value={h}>
                  {HARNESS_LABEL[h]}
                  {harnessOpts.ready(h) === false ? " (no API key)" : ""}
                </option>
              ))}
            </Select>
          </Field>
          <Field label="Model" htmlFor="model-input" hint="Pick a suggestion or type any model id your provider supports.">
            <ComboboxInput
              id="model-input"
              data-testid="model-input"
              mono
              disabled={ro}
              heading={`Suggested for ${HARNESS_LABEL[harness] ?? harness}`}
              options={modelOptions}
              value={spec.runtime.model ?? ""}
              onChange={(v) => set((d) => void (d.runtime.model = v))}
            />
          </Field>
          <ProviderSetupNotice
            className="md:col-span-2"
            harness={harness}
            clusterId={spec.runtime.clusterId}
            onUseDemo={ro ? undefined : () => set((d) => {
              d.runtime.harness = "demo";
              d.runtime.model = "demo";
              delete d.runtime.longRunning;
              delete d.runtime.sandboxEnvironment;
              delete d.runtime.repositories;
              d.runtime.providerBaseUrl = "";
            })}
          />
          <Field label="Cluster" htmlFor="cluster-select" hint="Choose a cluster to run on, or let yaaf pick one.">
            <Select
              id="cluster-select"
              data-testid="cluster-select"
              value={spec.runtime.clusterId ?? ""}
              onChange={(e) => set((d) => void (d.runtime.clusterId = e.target.value || undefined))}
            >
              <option value="">Automatic</option>
              {(clusters.data ?? []).map((c) => (
                <option key={c.id} value={c.id}>
                  {c.name} · {c.region} ({c.status})
                </option>
              ))}
            </Select>
          </Field>
          <Field label="Provider base URL" htmlFor="provider-url" hint="Optional. For self-hosted or OSS model gateways.">
            <Input
              id="provider-url"
              className="font-mono"
              placeholder="https://"
              value={spec.runtime.providerBaseUrl ?? ""}
              onChange={(e) => set((d) => void (d.runtime.providerBaseUrl = e.target.value))}
            />
          </Field>
          {harness !== "demo" && (sandboxes.data?.sandboxEnvironments.length || sandbox) && (
            <Field
              label="Sandbox environment"
              htmlFor="sandbox-select"
              hint="The image, packages, size and network of the machine the agent works in. It needs your own cluster or server."
            >
              <Select
                id="sandbox-select"
                data-testid="sandbox-select"
                value={sandboxKnown?.id ?? sandbox}
                onChange={(e) => set((d) => void (d.runtime.sandboxEnvironment = e.target.value || undefined))}
              >
                <option value="">None</option>
                {(sandboxes.data?.sandboxEnvironments ?? []).map((e) => (
                  <option key={e.id} value={e.id} disabled={ownImageOnly && !!e.image && e.id !== sandboxKnown?.id}>
                    {e.name}
                    {ownImageOnly && e.image ? ` (${HARNESS_LABEL[harness]} can't use its image)` : ""}
                  </option>
                ))}
                {sandbox && !sandboxKnown && <option value={sandbox}>{sandbox} (not found)</option>}
              </Select>
            </Field>
          )}
          {harness !== "demo" && (
            <Repositories
              value={spec.runtime.repositories ?? []}
              readOnly={ro}
              onChange={(next) => set((d) => void (d.runtime.repositories = next.length ? next : undefined))}
            />
          )}
          {canBeLongRunning(harness) && (
            <div className="md:col-span-2">
              <SwitchRow
                id="long-running"
                label="Long-running"
                description="For work that takes hours. A run goes on if its sandbox or the server stops, and takes messages while it works. The agent has to run on your own cluster or server."
                checked={!!spec.runtime.longRunning}
                disabled={ro}
                onCheckedChange={(v) => set((d) => void (d.runtime.longRunning = v || undefined))}
              />
            </div>
          )}
        </CardBody>
      </Card>

      <Card id="section-instructions">
        <CardHeader title="Instructions" description="System prompt, in Markdown. The same instructions are used by every harness." />
        <CardBody>
          <CodeEditor
            aria-label="System prompt"
            data-testid="system-prompt-input"
            language="markdown"
            value={spec.instructions.system ?? ""}
            readOnly={ro}
            minHeight="160px"
            maxHeight="420px"
            onChange={(v) => set((d) => void (d.instructions.system = v))}
          />
        </CardBody>
      </Card>

      <Card id="section-tools">
        <CardHeader title="Tools" description="Built-in tools and MCP servers available to the agent on every harness." />
        <CardBody className="flex flex-col divide-y divide-line-subtle py-0">
          <SwitchRow
            id="tool-memory"
            label="Cross-harness memory"
            description="Long-term memory that follows each user across harnesses and channels."
            checked={!!spec.tools.builtIn?.memory}
            disabled={ro}
            onCheckedChange={(v) => set((d) => void (d.tools.builtIn.memory = v))}
          />
          <SwitchRow
            id="tool-workspace"
            label="Workspace files"
            description="A sandboxed filesystem the agent can read and write."
            checked={!!spec.tools.builtIn?.workspace?.enabled}
            disabled={ro}
            onCheckedChange={(v) => set((d) => void (d.tools.builtIn.workspace.enabled = v))}
          />
          {spec.tools.builtIn?.workspace?.enabled && (
            <div className="animate-reveal grid gap-4 py-3 md:grid-cols-2">
              <Field label="Workspace persistence" htmlFor="ws-persist">
                <Select
                  id="ws-persist"
                  value={spec.tools.builtIn?.workspace?.persistence ?? "thread"}
                  onChange={(e) => set((d) => void (d.tools.builtIn.workspace.persistence = e.target.value))}
                >
                  <option value="run">Per run</option>
                  <option value="thread">Per thread</option>
                  <option value="user">Per user</option>
                </Select>
              </Field>
              <SwitchRow
                id="tool-bash"
                label="Shell access"
                description="Let the agent run commands in its sandbox."
                checked={!!spec.tools.builtIn?.workspace?.bash}
                disabled={ro}
                onCheckedChange={(v) => set((d) => void (d.tools.builtIn.workspace.bash = v))}
              />
            </div>
          )}
          <SwitchRow
            id="tool-web"
            label="Web pages"
            description="Let the agent read pages at addresses it is given or finds."
            checked={!!spec.tools.builtIn?.webFetch?.enabled}
            disabled={ro}
            onCheckedChange={(v) => set((d) => void (d.tools.builtIn.webFetch = { ...d.tools.builtIn.webFetch, enabled: v }))}
          />
          {spec.tools.builtIn?.webFetch?.enabled && (
            <div className="animate-reveal py-3">
              <Field
                label="Allowed hosts"
                htmlFor="web-hosts"
                hint="One per line, such as docs.example.com or *.example.com. Leave it empty for any public site. The rules of the agent's sandbox environment apply too."
              >
                <Textarea
                  id="web-hosts"
                  className="font-mono"
                  value={(spec.tools.builtIn.webFetch.allowedHosts ?? []).join("\n")}
                  readOnly={ro}
                  onChange={(e) => setWebHosts(e.target.value ? e.target.value.split("\n") : [])}
                  onBlur={() => !ro && setWebHosts((spec.tools.builtIn.webFetch?.allowedHosts ?? []).map((h) => h.trim()).filter(Boolean))}
                />
              </Field>
            </div>
          )}
          <div className="flex flex-col gap-2 py-3" data-testid="knowledge-section">
            <div>
              <div className="text-[13px] font-medium text-fg">Knowledge</div>
              <div className="text-xs text-fg-muted">
                Collections of documents that the agent can search. It sees their names and descriptions.{" "}
                <Link to="/knowledge" className="text-accent-text hover:underline">
                  Manage collections
                </Link>
              </div>
            </div>
            {knowledge.length > 0 && (
              <ul className="flex flex-col gap-1">
                {knowledge.map((id) => {
                  const c = collections.data?.collections.find((c) => c.id === id);
                  return (
                    <li key={id} className="flex items-center gap-2 text-[13px]" data-testid="agent-collection">
                      <Link to="/knowledge/$collectionId" params={{ collectionId: id }} className={cn("truncate text-fg hover:underline", !c && "font-mono text-xs")}>
                        {c?.name ?? id}
                      </Link>
                      {!c && collections.data && <span className="text-xs text-warning">deleted</span>}
                      {!ro && <IconButton label={`Remove ${c?.name ?? id}`} size="sm" icon={<X />} onClick={() => setKnowledge(knowledge.filter((k) => k !== id))} />}
                    </li>
                  );
                })}
              </ul>
            )}
            {!ro && (moreCollections.length > 0 || collections.data?.collections.length === 0) && (
              <Select
                aria-label="Add a collection"
                className="max-w-xs"
                value=""
                disabled={moreCollections.length === 0 || knowledge.length >= MAX_COLLECTIONS}
                onChange={(e) => e.target.value && setKnowledge([...knowledge, e.target.value])}
              >
                <option value="">{moreCollections.length === 0 ? "There are no collections yet" : knowledge.length >= MAX_COLLECTIONS ? `An agent can have ${MAX_COLLECTIONS}` : "Add a collection…"}</option>
                {moreCollections.map((c) => (
                  <option key={c.id} value={c.id}>
                    {c.name}
                  </option>
                ))}
              </Select>
            )}
          </div>
          <McpServers
            servers={spec.tools?.mcpServers ?? []}
            catalog={mcpCatalog.data ?? []}
            allowCustom={wsGov.data?.allowCustomMcpServers ?? true}
            agentId={spec.metadata.id}
            readOnly={ro}
            onChange={(list) => set((d) => void (d.tools.mcpServers = list))}
          />
          <div className="flex flex-col gap-2 py-3" data-testid="delegation-section">
            <div className="flex items-center justify-between gap-2">
              <div>
                <div className="text-[13px] font-medium text-fg">Multi-agent delegation</div>
                <div className="text-xs text-fg-muted">
                  Agents in this workspace that this one can call with the built-in{" "}
                  <span className="font-mono">delegate_to_agent</span> MCP tool. In prod it can call only the ones that are in prod too.
                </div>
              </div>
              {selectedDelegates.length > 0 && <Badge tone="accent">{selectedDelegates.length} enabled</Badge>}
            </div>
            {delegatableAgents.length === 0 ? (
              <p className="text-xs text-fg-muted">Create another agent in this workspace first.</p>
            ) : (
              <div className="flex flex-wrap gap-2">
                {delegatableAgents.map((a) => {
                  const active = selectedDelegates.includes(a.id);
                  const label = activeSpecOf(a)?.metadata?.name || a.id;
                  return (
                    <button
                      key={a.id}
                      type="button"
                      disabled={ro}
                      data-testid={`delegate-agent-toggle-${a.id}`}
                      aria-pressed={active}
                      onClick={() => toggleDelegate(a.id)}
                      className={cn(
                        "inline-flex items-center gap-1.5 rounded-sm border px-2.5 py-1 text-xs transition-colors",
                        active
                          ? "border-accent bg-accent-subtle text-accent-text font-medium"
                          : "border-line bg-surface text-fg-secondary hover:bg-subtle",
                        ro && "cursor-not-allowed opacity-60",
                      )}
                    >
                      <span>{label}</span>
                      <span className="font-mono text-[10px] opacity-70">{a.id}</span>
                      {active && !a.environments?.prod && <span className="text-[10px] text-warning">not in prod</span>}
                    </button>
                  );
                })}
              </div>
            )}
          </div>
        </CardBody>
      </Card>

      <Card id="section-policies">
        <CardHeader
          title="Tool rules and limits"
          description="Allow, warn, ask for approval or block, by tool name. yaaf checks the rules before every tool call."
        />
        <CardBody className="flex flex-col gap-5">
          {(wsGov.data?.rules?.length ?? 0) > 0 && (
            <div className="flex flex-col gap-2 rounded-sm border border-line bg-subtle p-3" data-testid="inherited-ws-policies">
              <div className="flex items-center justify-between gap-2 text-xs">
                <span className="flex items-center gap-1.5 font-medium text-fg">
                  <Shield className="size-3.5 text-accent-text" />
                  Workspace rules (always apply)
                </span>
                <Link to="/integrations" className="text-accent-text hover:underline">
                  Manage in Integrations
                </Link>
              </div>
              <div className="flex flex-wrap gap-1.5">
                {wsGov.data!.rules
                  .filter((r) => r.enabled !== false)
                  .map((r, i) => (
                    <span
                      key={r.id ?? `${r.pattern}-${i}`}
                      className="inline-flex items-center gap-1.5 rounded-sm border border-line bg-surface px-2 py-1 text-xs"
                    >
                      <PolicyActionBadge action={r.action} />
                      <span className="font-mono text-fg">{r.pattern}{r.command ? ` ${r.command}` : ""}</span>
                    </span>
                  ))}
              </div>
            </div>
          )}

          <div className="flex flex-col gap-2">
            <span className="text-[13px] font-medium text-fg">This agent's rules</span>
            <ToolPolicyEditor
              rules={(spec.policies?.toolRules ?? []) as ToolPolicyRule[]}
              scope="agent"
              readOnly={ro}
              suggestions={discoveredToolSuggestions}
              testIdPrefix="agent-policy"
              onChange={(next) => set((d) => void (d.policies.toolRules = next))}
            />
          </div>

          <Field
            label="Require approval for (quick list)"
            htmlFor="approvals-input"
            hint="Tools or patterns that need a person's approval, e.g. github:create_issue or github:*."
          >
            <TagInput
              id="approvals-input"
              values={spec.policies?.approvals?.requireApprovalFor ?? []}
              placeholder="Add a tool and press Enter"
              readOnly={ro}
              onChange={(v) => set((d) => void (d.policies.approvals.requireApprovalFor = v))}
            />
          </Field>
          <Field
            label="Who can approve"
            htmlFor="approvers-select"
            hint="With your team only, the person talking to the agent sees that the call is waiting. Your team answers on the Approvals page or in the Slack approvals channel."
          >
            <Select
              id="approvers-select"
              data-testid="approvers-select"
              value={spec.policies?.approvals?.approvers === "staff" ? "staff" : "anyone"}
              disabled={ro}
              onChange={(e) =>
                set((d) => {
                  if (e.target.value === "staff") d.policies.approvals.approvers = "staff";
                  else delete d.policies.approvals.approvers;
                })
              }
            >
              <option value="anyone">The person talking to the agent, or your team</option>
              <option value="staff">Your team only</option>
            </Select>
          </Field>
          <div className="grid gap-4 md:grid-cols-2">
            <Field label="Max turns per run" htmlFor="max-turns">
              <Input
                id="max-turns"
                type="number"
                min={1}
                value={spec.policies.budgets?.maxTurnsPerRun ?? ""}
                placeholder="Unlimited"
                onChange={(e) =>
                  set((d) => {
                    d.policies.budgets = { ...d.policies.budgets, maxTurnsPerRun: e.target.value ? Number(e.target.value) : undefined };
                  })
                }
              />
            </Field>
            <Field label="Sandbox timeout (seconds)" htmlFor="timeout-sec">
              <Input
                id="timeout-sec"
                type="number"
                min={1}
                value={spec.policies.budgets?.sandboxTimeoutSec ?? ""}
                placeholder="Default"
                onChange={(e) =>
                  set((d) => {
                    d.policies.budgets = { ...d.policies.budgets, sandboxTimeoutSec: e.target.value ? Number(e.target.value) : undefined };
                  })
                }
              />
            </Field>
          </div>
        </CardBody>
      </Card>

      <Card id="section-channels">
        <CardHeader title="Channels" description="Where end users can reach this agent. Configure Slack and Teams apps under Channels." />
        <CardBody className="flex flex-col divide-y divide-line-subtle py-0">
          {(["web", "slack", "teams"] as const).map((ch) => (
            <SwitchRow
              key={ch}
              id={`channel-${ch}`}
              label={ch === "web" ? "Web & API" : ch === "slack" ? "Slack" : "Microsoft Teams"}
              checked={!!spec.channels?.[ch]}
              disabled={ro}
              onCheckedChange={(v) => set((d) => void (d.channels = { ...d.channels, [ch]: v }))}
            />
          ))}
        </CardBody>
      </Card>
    </fieldset>
  );
};

/** Free-form list of strings shown as removable chips. */
const TagInput: React.FC<{ id: string; values: string[]; onChange: (v: string[]) => void; placeholder?: string; readOnly?: boolean }> = ({
  id,
  values,
  onChange,
  placeholder,
  readOnly,
}) => {
  const [text, setText] = useState("");
  const add = () => {
    const parts = text.split(",").map((s) => s.trim()).filter(Boolean);
    if (parts.length) onChange(Array.from(new Set([...values, ...parts])));
    setText("");
  };
  return (
    <div className="flex min-h-8 flex-wrap items-center gap-1.5 rounded-sm border border-line bg-surface px-1.5 py-1 shadow-sm focus-within:border-accent focus-within:ring-3 focus-within:ring-accent-subtle">
      {values.map((v) => (
        <Badge key={v} tone="neutral" size="md" className="font-mono">
          {v}
          {!readOnly && (
            <button type="button" aria-label={`Remove ${v}`} className="cursor-pointer text-fg-muted hover:text-fg" onClick={() => onChange(values.filter((x) => x !== v))}>
              <X className="size-3" />
            </button>
          )}
        </Badge>
      ))}
      {!readOnly && (
        <input
          id={id}
          data-testid={id}
          value={text}
          placeholder={values.length ? "" : placeholder}
          onChange={(e) => setText(e.target.value)}
          onBlur={add}
          onKeyDown={(e) => {
            if (e.key === "Enter" || e.key === ",") {
              e.preventDefault();
              add();
            } else if (e.key === "Backspace" && !text && values.length) {
              onChange(values.slice(0, -1));
            }
          }}
          className="h-6 min-w-32 flex-1 bg-transparent px-1 font-mono text-[13px] text-fg placeholder:font-sans placeholder:text-fg-subtle focus:outline-none"
        />
      )}
    </div>
  );
};

// The harnesses whose runs can go on in another sandbox.
const canBeLongRunning = (h: HarnessName) => h !== "antigravity-sdk" && h !== "demo";

const EMPTY_SERVER: MCPServerSpec = { name: "", transport: "streamable-http", url: "", auth: { type: "none" } };

const McpServers: React.FC<{
  servers: MCPServerSpec[];
  catalog: MCPServerRecord[];
  allowCustom: boolean;
  agentId?: string;
  onChange: (s: MCPServerSpec[]) => void;
  readOnly: boolean;
}> = ({ servers, catalog, allowCustom, agentId, onChange, readOnly }) => {
  const can = useCan();
  const isAdmin = can("admin");
  const grantMCP = useGrantMCPServerAccess();
  const [editing, setEditing] = useState<{ index: number; value: MCPServerSpec } | null>(null);
  const [catalogPick, setCatalogPick] = useState("");

  const { optedInCatalog, needsOptInCatalog } = useMemo(() => {
    const attached = new Set(servers.map((s) => s.name.toLowerCase()));
    const optedIn: MCPServerRecord[] = [];
    const needsOptIn: MCPServerRecord[] = [];
    for (const c of catalog) {
      if (!c.enabled || attached.has(c.name.toLowerCase())) continue;
      const allowed = c.accessMode === "all" || (Boolean(agentId) && (c.allowedAgentIds ?? []).includes(agentId!));
      if (allowed) optedIn.push(c);
      else needsOptIn.push(c);
    }
    return { optedInCatalog: optedIn, needsOptInCatalog: needsOptIn };
  }, [catalog, servers, agentId]);

  const attachFromCatalog = (id: string) => {
    const rec = catalog.find((c) => c.id === id);
    if (!rec) return;
    const allowed = rec.accessMode === "all" || (Boolean(agentId) && (rec.allowedAgentIds ?? []).includes(agentId!));
    if (!allowed && isAdmin && agentId) {
      grantMCP.mutate({ id: rec.id, agentId });
    }
    onChange([
      ...servers,
      {
        id: rec.id,
        name: rec.name,
        transport: rec.transport,
        url: rec.url,
        auth: structuredClone(rec.auth),
      },
    ]);
    setCatalogPick("");
  };

  return (
    <div className="flex flex-col gap-3 py-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-col gap-0.5">
          <span className="text-[13px] font-medium text-fg">MCP servers (opt-in)</span>
          <span className="text-xs text-fg-muted">
            An agent only gets tools from servers you attach and opt in.
            {!isAdmin && needsOptInCatalog.length > 0
              ? ` ${needsOptInCatalog.length} more workspace server${needsOptInCatalog.length === 1 ? "" : "s"} ${needsOptInCatalog.length === 1 ? "needs" : "need"} an admin to opt this agent in.`
              : ""}
          </span>
        </div>
        {!readOnly && (
          <div className="flex flex-wrap items-center gap-2">
            {(optedInCatalog.length > 0 || (isAdmin && needsOptInCatalog.length > 0)) && (
              <Select
                aria-label="Attach MCP server from workspace catalog"
                data-testid="attach-catalog-mcp-select"
                className="w-56"
                value={catalogPick}
                onChange={(e) => {
                  const id = e.target.value;
                  if (id) attachFromCatalog(id);
                }}
              >
                <option value="">Attach from catalog…</option>
                {optedInCatalog.length > 0 && (
                  <optgroup label="Allowed for this agent">
                    {optedInCatalog.map((c) => (
                      <option key={c.id} value={c.id}>
                        {c.name} ({c.discoveredTools?.length ?? 0} tools)
                      </option>
                    ))}
                  </optgroup>
                )}
                {isAdmin && needsOptInCatalog.length > 0 && (
                  <optgroup label="Opt in & attach (admin)">
                    {needsOptInCatalog.map((c) => (
                      <option key={c.id} value={c.id}>
                        + Opt in: {c.name} ({c.discoveredTools?.length ?? 0} tools)
                      </option>
                    ))}
                  </optgroup>
                )}
              </Select>
            )}
            <Button
              size="sm"
              disabled={!allowCustom}
              title={!allowCustom ? "This workspace only allows MCP servers from its catalog" : undefined}
              onClick={() => setEditing({ index: -1, value: structuredClone(EMPTY_SERVER) })}
              data-testid="add-mcp-server"
            >
              <Plus /> Add custom
            </Button>
          </div>
        )}
      </div>
      {servers.length === 0 ? (
        <EmptyState icon={<Plug />} title="No MCP servers" description="Attach a server from the workspace catalog or add one to give this agent external tools." className="py-6" />
      ) : (
        <ul className="flex flex-col divide-y divide-line-subtle rounded-sm border border-line" data-testid="mcp-servers">
          {servers.map((s, i) => {
            const cat = catalog.find((c) => c.id === s.id || c.name.toLowerCase() === s.name.toLowerCase());
            return (
              <li key={`${s.name}-${i}`} className="flex flex-wrap items-center gap-3 px-3 py-2.5">
                <Plug className="size-4 text-fg-muted" />
                <div className="flex min-w-0 flex-1 flex-col">
                  <span className="flex items-center gap-2 font-mono text-[13px] font-medium text-fg">
                    {s.name}
                    {cat && <Badge tone="outline">Catalog</Badge>}
                    {(s.allowedTools?.length ?? 0) > 0 && <Badge tone="success">{s.allowedTools!.length} allowed</Badge>}
                    {(s.blockedTools?.length ?? 0) > 0 && <Badge tone="danger">{s.blockedTools!.length} blocked</Badge>}
                  </span>
                  <span className="truncate font-mono text-xs text-fg-muted">{s.url}</span>
                </div>
                <Badge tone={s.auth?.type === "end-user-oauth" ? "accent" : "outline"}>
                  {s.auth?.type === "end-user-oauth" ? `OAuth · ${s.auth?.provider ?? "?"}` : s.auth?.type === "workspace-oauth" ? `Workspace account · ${s.auth?.provider ?? "?"}` : s.auth?.type === "workspace-secret" ? "Workspace secret" : "No auth"}
                </Badge>
                {!readOnly && (
                  <>
                    <Button size="sm" variant="ghost" onClick={() => setEditing({ index: i, value: structuredClone(s) })}>
                      Edit
                    </Button>
                    <IconButton label={`Remove ${s.name}`} size="sm" icon={<Trash2 />} onClick={() => onChange(servers.filter((_, j) => j !== i))} />
                  </>
                )}
              </li>
            );
          })}
        </ul>
      )}
      <McpServerDialog
        state={editing}
        catalog={catalog}
        onClose={() => setEditing(null)}
        onSave={(v) => {
          if (!editing) return;
          const next = [...servers];
          if (editing.index < 0) next.push(v);
          else next[editing.index] = v;
          onChange(next);
          setEditing(null);
        }}
      />
    </div>
  );
};

const McpServerDialog: React.FC<{
  state: { index: number; value: MCPServerSpec } | null;
  catalog: MCPServerRecord[];
  onClose: () => void;
  onSave: (v: MCPServerSpec) => void;
}> = ({ state, catalog, onClose, onSave }) => {
  const [v, setV] = useState<MCPServerSpec>(EMPTY_SERVER);
  useEffect(() => {
    if (state) setV({ ...EMPTY_SERVER, ...state.value, auth: state.value.auth ?? { type: "none" } });
  }, [state]);
  const valid = /^[a-z0-9][a-z0-9-_]*$/i.test(v.name) && /^https?:\/\//.test(v.url);
  const matchedCat = catalog.find((c) => c.id === v.id || c.name.toLowerCase() === v.name.toLowerCase());
  return (
    <Dialog open={!!state} onOpenChange={(o) => !o && onClose()}>
      <DialogContent
        title={state && state.index >= 0 ? `Edit ${state.value.name}` : "Add MCP server"}
        footer={
          <>
            <Button onClick={onClose}>Cancel</Button>
            <Button variant="primary" disabled={!valid} onClick={() => onSave(v)} data-testid="save-mcp-server">
              Save
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-4">
          <Field label="Name" htmlFor="mcp-name" hint="Tools are exposed as name:tool, e.g. github:create_issue.">
            <Input id="mcp-name" className="font-mono" value={v.name} onChange={(e) => setV({ ...v, name: e.target.value })} />
          </Field>
          <Field label="URL" htmlFor="mcp-url">
            <Input id="mcp-url" className="font-mono" placeholder="https://" value={v.url} onChange={(e) => setV({ ...v, url: e.target.value })} />
          </Field>
          <Field label="Authentication" htmlFor="mcp-auth">
            <Select
              id="mcp-auth"
              value={v.auth.type}
              onChange={(e) => setV({ ...v, auth: { type: e.target.value as MCPServerSpec["auth"]["type"] } })}
            >
              <option value="none">None</option>
              <option value="end-user-oauth">End-user OAuth (each user connects their own account)</option>
              {/* Only a catalog server can have it. Shown so that such a server doesn't read as "None". */}
              {v.auth.type === "workspace-oauth" && <option value="workspace-oauth">Workspace account (set in the catalog)</option>}
              <option value="workspace-secret">Workspace secret</option>
            </Select>
          </Field>
          {v.auth.type === "end-user-oauth" && (
            <div className={cn("animate-reveal", "grid gap-4 md:grid-cols-2")}>
              <Field label="OAuth provider" htmlFor="mcp-provider">
                <Input id="mcp-provider" value={v.auth.provider ?? ""} onChange={(e) => setV({ ...v, auth: { ...v.auth, provider: e.target.value } })} />
              </Field>
              <Field label="Scopes" htmlFor="mcp-scopes" hint="Comma separated">
                <Input
                  id="mcp-scopes"
                  value={(v.auth.scopes ?? []).join(", ")}
                  onChange={(e) => setV({ ...v, auth: { ...v.auth, scopes: e.target.value.split(",").map((s) => s.trim()).filter(Boolean) } })}
                />
              </Field>
            </div>
          )}
          {v.auth.type === "workspace-secret" && (
            <Field className="animate-reveal" label="Secret reference" htmlFor="mcp-secret" hint="Name of a secret in your vault, never the secret itself.">
              <Input id="mcp-secret" className="font-mono" value={v.auth.secretRef ?? ""} onChange={(e) => setV({ ...v, auth: { ...v.auth, secretRef: e.target.value } })} />
            </Field>
          )}
          <Field
            label="Allowed tools (optional allowlist)"
            htmlFor="mcp-allowed-tools"
            hint="Leave empty to allow all tools from this server. Supports wildcards like list_*."
          >
            <TagInput
              id="mcp-allowed-tools"
              values={v.allowedTools ?? []}
              placeholder="e.g. list_repos, get_*"
              onChange={(list) => setV({ ...v, allowedTools: list })}
            />
          </Field>
          <Field
            label="Blocked tools (optional denylist)"
            htmlFor="mcp-blocked-tools"
            hint="The agent can't see or call these. Supports wildcards like delete_*."
          >
            <TagInput
              id="mcp-blocked-tools"
              values={v.blockedTools ?? []}
              placeholder="e.g. delete_*"
              onChange={(list) => setV({ ...v, blockedTools: list })}
            />
          </Field>
          {matchedCat?.discoveredTools && matchedCat.discoveredTools.length > 0 && (
            <div className="flex flex-col gap-1.5 text-xs text-fg-muted">
              <span>Discovered tools on {matchedCat.name}:</span>
              <div className="flex flex-wrap gap-1">
                {matchedCat.discoveredTools.map((t) => (
                  <Badge key={t.name} tone="outline" className="font-mono">
                    {t.name}
                  </Badge>
                ))}
              </div>
            </div>
          )}
        </div>
      </DialogContent>
    </Dialog>
  );
};

/** The Git repositories that the agent works in. The JSON editor has the rarer settings. */
const Repositories: React.FC<{ value: GitRepository[]; readOnly: boolean; onChange: (next: GitRepository[]) => void }> = ({ value, readOnly, onChange }) => {
  const change = (i: number, next: Partial<GitRepository>) => onChange(value.map((r, n) => (n === i ? { ...r, ...next } : r)));
  return (
    <div className="flex flex-col gap-2 md:col-span-2" data-testid="repositories">
      <div className="flex items-center justify-between gap-4">
        <div>
          <div className="text-[13px] font-medium text-fg">Git repositories</div>
          <p className="text-xs text-fg-muted">
            Checked out in the agent's workspace. It needs your own cluster or server.{" "}
            <Link to="/integrations" search={{ tab: "git" }} className="text-accent-text hover:underline">
              Git access
            </Link>{" "}
            decides which branches it may push.
          </p>
        </div>
        {!readOnly && value.length < 10 && (
          <Button size="sm" onClick={() => onChange([...value, { url: "" }])} data-testid="add-repository">
            <Plus /> Add repository
          </Button>
        )}
      </div>
      {value.map((r, i) => (
        <div key={i} className="flex flex-wrap items-center gap-2" data-testid="repository-row">
          <Input
            aria-label="Repository address"
            className="min-w-64 flex-1 font-mono"
            placeholder="https://github.com/acme/shop"
            value={r.url}
            onChange={(e) => change(i, { url: e.target.value })}
          />
          <Input aria-label="Branch" className="w-40 font-mono" placeholder="Default branch" value={r.branch ?? ""} onChange={(e) => change(i, { branch: e.target.value || undefined })} />
          <Select
            aria-label="Pushes"
            className="w-36"
            value={repositoryIsReadOnly(r) ? "read" : "push"}
            onChange={(e) => change(i, e.target.value === "read" ? { readOnly: true, push: undefined } : { readOnly: undefined, push: r.push?.length ? r.push : undefined })}
          >
            <option value="push">Can push</option>
            <option value="read">Read only</option>
          </Select>
          {!readOnly && (
            <IconButton label="Remove repository" size="sm" icon={<Trash2 />} onClick={() => onChange(value.filter((_, n) => n !== i))} />
          )}
        </div>
      ))}
    </div>
  );
};
