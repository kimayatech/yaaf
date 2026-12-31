import React, { useEffect, useMemo, useRef, useState } from "react";
import { Link } from "@tanstack/react-router";
import { useQueryClient } from "@tanstack/react-query";
import { YaafChat, type ActionHandler, type Bundle, type BundleApplyResult, type HarnessName } from "@yaaf-ai/react";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { API_BASE, STUDIO_END_USER, client } from "../api/client";
import { qk, useWorkspace } from "../api/hooks";
import { useCan, useCurrentUser } from "../auth";
import { useTheme } from "../theme";
import { Button, Card, CardBody, CardHeader, Combobox, Field, Select, Skeleton } from "../ui";
import { friendlyMessage } from "../lib/errors";
import { HARNESS_DEFAULT_MODEL } from "../lib/format";
import { ReadOnlyNotice } from "../components/app/common";
import { ErrorBoundary } from "../components/app/ErrorState";
import { ProviderSetupNotice, useHarnessOptions } from "../components/app/ProviderSetup";

const STEP_VERB: Record<string, string> = { create: "Create", update: "Update", unchanged: "Keep", delete: "Delete" };
const STEP_KIND: Record<string, string> = { toolServer: "tool server", agent: "agent", schedule: "schedule", access: "access", evals: "eval cases" };

type Confirm = { bundle: Bundle; plan: BundleApplyResult; answer: (apply: boolean) => void };

/** What the model sent as a bundle. It is checked by the server; here it only has to be an object. */
function bundleOf(args: unknown): Bundle {
  const b = (args as { bundle?: unknown } | null)?.bundle;
  if (!b || typeof b !== "object" || Array.isArray(b)) throw new Error('give the bundle as an object in "bundle"');
  return b as Bundle;
}

/** A chat with an agent that sets up the workspace by writing and applying a bundle, at /agents/assistant. */
export const SetupAssistantPage: React.FC = () => {
  const can = useCan();
  return (
    <Page>
      <PageHeader
        title="Setup assistant"
        description="Say what you need, and the assistant sets up the agents, their tool servers and schedules. It asks before it creates anything, and it works with your own access."
        crumbs={[{ label: "Agents", to: "/agents" }, { label: "New agent", to: "/agents/new" }]}
      />
      <PageBody>
        {can("developer") ? <Assistant /> : <ReadOnlyNotice min="developer" what="that the assistant sets up agents for developers and admins" />}
      </PageBody>
    </Page>
  );
};

const Assistant: React.FC = () => {
  const ws = useWorkspace();
  const role = useCurrentUser().principal.role;
  const { theme } = useTheme();
  const qc = useQueryClient();
  const clusterId = ws.data?.defaultClusterId || "local";
  const harnessOpts = useHarnessOptions(clusterId);

  // The assistant runs on the workspace's harness and model, or on one that has a key. The
  // demo harness replies with scripted text, so it can't do this work.
  const [harness, setHarness] = useState<HarnessName>((ws.data?.defaultHarness as HarnessName) || "claude-agent-sdk");
  const [model, setModel] = useState(ws.data?.defaultModel || HARNESS_DEFAULT_MODEL[harness]);
  const touched = useRef(false);
  const readiness = harnessOpts.harnesses.map((h) => `${h}:${harnessOpts.ready(h)}`).join(",");
  useEffect(() => {
    if (touched.current || ws.isPending) return;
    let pick = (ws.data?.defaultHarness as HarnessName) || "claude-agent-sdk";
    let pickModel = ws.data?.defaultModel || HARNESS_DEFAULT_MODEL[pick];
    if (harnessOpts.loaded && !harnessOpts.remote && (pick === "demo" || harnessOpts.ready(pick) === false)) {
      const withKey = harnessOpts.harnesses.find((h) => h !== "demo" && !harnessOpts.entry(h)?.keyless && harnessOpts.ready(h));
      if (withKey) {
        pick = withKey as HarnessName;
        pickModel = harnessOpts.defaultModel(withKey) || withKey;
      }
    }
    setHarness(pick);
    setModel(pickModel);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [ws.isPending, ws.data?.defaultHarness, ws.data?.defaultModel, harnessOpts.loaded, harnessOpts.remote, readiness]);
  const usable = harness !== "demo" && Boolean(model.trim());

  const [threadId, setThreadId] = useState<string | null>(null);
  const [starting, setStarting] = useState(false);
  const [error, setError] = useState("");
  const start = async () => {
    setStarting(true);
    setError("");
    try {
      const { agentId } = await client.ensureSetupAssistant({ harness, model: model.trim() });
      void qc.invalidateQueries({ queryKey: ["agents"] });
      setThreadId((await client.createThread(agentId, STUDIO_END_USER)).id);
    } catch (err) {
      setError(friendlyMessage(err));
    } finally {
      setStarting(false);
    }
  };

  const [confirm, setConfirm] = useState<Confirm | null>(null);
  const runtime = useMemo(() => ({ harness, model: model.trim() }), [harness, model]);
  const actions = useMemo<Record<string, ActionHandler>>(
    () => ({
      async get_workspace() {
        const [agents, servers, gallery, applied] = await Promise.all([
          client.listAgents(),
          client.listMCPServers(),
          client.listMCPGallery(),
          client.listBundles(),
        ]);
        return {
          role,
          agents: agents.map((a) => ({ id: a.id, name: a.versions[a.latestVersion]?.metadata.name })),
          toolServers: servers.map((s) => ({ name: s.name, url: s.url, sign_in: s.auth?.type })),
          knownToolServers: gallery.map((g) => ({ gallery: g.key, name: g.name, description: g.description })),
          appliedBundles: applied.map((b) => ({ name: b.name, version: b.version, agents: Object.keys(b.agents ?? {}) })),
        };
      },
      async list_templates() {
        return (await client.listBundleTemplates()).map((t) => ({ name: t.name, title: t.title, description: t.description }));
      },
      async get_template(args: { name?: string }) {
        const t = (await client.listBundleTemplates()).find((b) => b.name === args?.name);
        if (!t) throw new Error(`there is no template called ${String(args?.name)}`);
        return t;
      },
      async plan_bundle(args: unknown) {
        return client.applyBundle(bundleOf(args), { runtime, dryRun: true });
      },
      async apply_bundle(args: unknown) {
        const bundle = bundleOf(args);
        const plan = await client.applyBundle(bundle, { runtime, dryRun: true });
        const go = await new Promise<boolean>((answer) => setConfirm({ bundle, plan, answer }));
        setConfirm(null);
        if (!go) return "The person looked at the plan and chose not to apply it. Ask what they want changed.";
        try {
          return await client.applyBundle(bundle, { runtime });
        } finally {
          void qc.invalidateQueries({ queryKey: ["agents"] });
          void qc.invalidateQueries({ queryKey: qk.mcpServers });
          void qc.invalidateQueries({ queryKey: ["schedules"] });
        }
      },
    }),
    [role, runtime, qc],
  );
  // Leaving the page answers a question that is still open.
  const open = useRef<Confirm | null>(null);
  open.current = confirm;
  useEffect(() => () => open.current?.answer(false), []);

  if (!threadId) {
    return (
      <Card className="max-w-2xl" data-testid="setup-assistant-start">
        <CardHeader title="Which model should the assistant use?" description="The agents it sets up start on the same one. You can change that per agent later." />
        <CardBody className="flex flex-col gap-4">
          {ws.isPending ? (
            <Skeleton className="h-16" />
          ) : (
            <div className="grid gap-4 sm:grid-cols-2">
              <Field label="Harness" htmlFor="assistant-harness">
                <Select
                  id="assistant-harness"
                  data-testid="assistant-harness"
                  value={harness}
                  onChange={(e) => {
                    touched.current = true;
                    setHarness(e.target.value as HarnessName);
                    setModel(harnessOpts.defaultModel(e.target.value));
                  }}
                >
                  {harnessOpts.harnesses
                    .filter((v) => v !== "demo" || harness === "demo")
                    .map((v) => (
                      <option key={v} value={v}>
                        {harnessOpts.label(v)}
                        {harnessOpts.ready(v) === false ? " (no API key)" : ""}
                      </option>
                    ))}
                </Select>
              </Field>
              <Field label="Model" htmlFor="assistant-model">
                <Combobox
                  id="assistant-model"
                  value={model}
                  onChange={(m) => {
                    touched.current = true;
                    setModel(m);
                  }}
                  options={harnessOpts.models(harness).map((m) => ({ value: m }))}
                  allowCustom
                  mono
                />
              </Field>
            </div>
          )}
          {harness === "demo" ? (
            <p className="text-[13px] text-fg-secondary" data-testid="assistant-needs-model">
              The assistant needs a real model, and this workspace has no model key yet. Add one under{" "}
              <Link to="/integrations" search={{ tab: "models" }}>
                Integrations
              </Link>
              , or start from a template on the <Link to="/agents/new">New agent</Link> page, which needs none.
            </p>
          ) : (
            <ProviderSetupNotice harness={harness} clusterId={clusterId} />
          )}
          {error && (
            <p role="alert" className="text-[13px] text-danger">
              {error}
            </p>
          )}
          <div>
            <Button onClick={() => void start()} disabled={!usable || ws.isPending} loading={starting} data-testid="assistant-start">
              Start
            </Button>
          </div>
        </CardBody>
      </Card>
    );
  }

  return (
    <div className="flex h-[calc(100vh-13rem)] min-h-[24rem] max-w-4xl flex-col gap-3" data-testid="setup-assistant">
      {confirm && (
        <Card data-testid="assistant-confirm">
          <CardHeader
            title={`Apply ${confirm.plan.name} ${confirm.plan.version}?`}
            description={confirm.plan.previous ? `This workspace has version ${confirm.plan.previous}.` : "Nothing is created until you say so."}
          />
          <CardBody className="flex flex-col gap-3 text-[13px]">
            <ul className="flex flex-col gap-1">
              {confirm.plan.steps.map((s) => (
                <li key={`${s.kind}-${s.name}`} className={s.action === "unchanged" ? "text-fg-muted" : "text-fg-secondary"}>
                  {STEP_VERB[s.action] ?? s.action} {s.kind === "access" || s.kind === "evals" ? "" : "the "}{STEP_KIND[s.kind] ?? s.kind}{s.kind === "access" ? ":" : ""} <span className="font-medium text-fg">{s.name}</span>
                  {s.changes?.length ? ` (${s.changes.join(", ")})` : ""}
                  {s.detail ? <span className="block text-xs text-fg-muted">{s.detail}</span> : null}
                </li>
              ))}
            </ul>
            {confirm.plan.needs?.length ? (
              <p className="text-xs text-fg-muted">
                Still to connect under Integrations: {confirm.plan.needs.map((n) => `${n.name} (for ${n.toolServer})`).join(", ")}.
              </p>
            ) : null}
            <p className="text-xs text-fg-muted">Agents are created in dev. Nothing reaches your users until you promote it to prod.</p>
            <div className="flex gap-2">
              <Button onClick={() => confirm.answer(true)} data-testid="assistant-confirm-apply">
                Apply
              </Button>
              <Button variant="secondary" onClick={() => confirm.answer(false)} data-testid="assistant-confirm-decline">
                Don't apply
              </Button>
            </div>
          </CardBody>
        </Card>
      )}
      <div className="min-h-0 flex-1">
        <ErrorBoundary area="Setup assistant">
          <YaafChat
            baseUrl={API_BASE}
            threadId={threadId}
            theme={theme}
            agentName="Setup assistant"
            placeholder="What should your agents do?"
            suggestedPrompts={[
              "An assistant inside our product that answers customers' questions",
              "A copilot in Slack for our engineering team, with GitHub and Linear",
              "A report on our open issues every Monday morning",
            ]}
            actions={actions}
          />
        </ErrorBoundary>
      </div>
    </div>
  );
};
