import React, { useEffect, useMemo, useRef, useState } from "react";
import { Link } from "@tanstack/react-router";
import { useQueryClient } from "@tanstack/react-query";
import {
  YaafChat,
  type ActionHandler,
  type Bundle,
  type BundleApplyResult,
  type BundleStep,
  type BundleStepFacts,
  type HarnessName,
} from "@yaaf-ai/react";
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
const STEP_KIND: Record<string, string> = { toolServer: "tool server", agent: "agent", schedule: "schedule", trigger: "trigger", access: "access", evals: "eval cases" };

type Confirm = {
  bundle: Bundle;
  answers: Record<string, string>;
  plan: BundleApplyResult;
  answer: (apply: boolean) => void;
};

/** The answers the model sent for the bundle's questions. */
function answersOf(args: unknown): Record<string, string> {
  const a = (args as { answers?: unknown } | null)?.answers;
  const out: Record<string, string> = {};
  if (a && typeof a === "object" && !Array.isArray(a)) {
    for (const [k, v] of Object.entries(a)) if (typeof v === "string") out[k] = v;
  }
  return out;
}

const SIGN_IN: Record<string, string> = {
  none: "no sign-in",
  "end-user-oauth": "each user signs in with their own account",
  "workspace-oauth": "the workspace's account",
};

/** Where a tool server is and how it signs in. A workspace secret is named, because it is sent to that address. */
function serverText(f: NonNullable<BundleStepFacts["ownToolServers"]>[number]): string {
  const type = f.authType || "none";
  const signIn =
    type === "workspace-secret"
      ? `sends the workspace secret ${f.secretRef || "(unnamed)"}`
      : (SIGN_IN[type] ?? type) + (f.provider ? ` (${f.provider})` : "");
  return `${f.url || "No address"}, ${signIn}${f.sendIdentity ? ", and each user's id and account id" : ""}`;
}

const DEFAULT_ACTION: Record<string, string> = {
  allow: "Tool calls run without approval, unless a rule says otherwise",
  warn: "Tool calls run without approval, unless a rule says otherwise",
  approve: "Tool calls wait for approval, unless a rule allows them",
  block: "Tool calls are blocked, unless a rule allows them",
};

/**
 * What a person should see before they agree to a step: where a new tool server is and
 * what is sent to it, when a schedule runs, what starts a trigger, whether a new one of
 * either starts switched on, and
 * what an agent's tools do without a rule. The server reads these from the bundle as it
 * applies it, so the lines can't differ from what happens.
 */
function stepFacts(s: BundleStep): string[] {
  const f = s.facts;
  if (!f) return [];
  if (s.kind === "toolServer") return [serverText(f)];
  if (s.kind === "schedule") {
    return [`${f.cron ?? ""} (UTC)${f.enabled === undefined ? "" : `, starts switched ${f.enabled ? "on" : "off"}`}`];
  }
  if (s.kind === "trigger") {
    const from =
      f.source === "github"
        ? `Starts on GitHub events ${(f.events ?? []).join(", ")}${f.repositories?.length ? ` in ${f.repositories.join(", ")}` : ""}${f.bots ? ", also when another app caused them" : ""}${f.checkout ? ", and the agent works in the event's repository" : ""}`
        : "Starts on a signed webhook";
    return [`${from}${f.work ? ", each event as a piece of work" : ""}${f.environment ? `, runs the agent's ${f.environment} version` : ""}, at most ${f.runsPerDay ?? 0} runs a day${f.enabled === undefined ? "" : `, starts switched ${f.enabled ? "on" : "off"}`}`];
  }
  if (s.kind === "agent") {
    return [
      ...(f.defaultAction && DEFAULT_ACTION[f.defaultAction] ? [DEFAULT_ACTION[f.defaultAction]] : []),
      ...(f.allowRules?.length ? [`Run without approval: ${f.allowRules.join(", ")}`] : []),
      ...(f.ownToolServers ?? []).map((t) => `Its own tool server ${t.name ?? ""}: ${serverText(t)}`),
    ];
  }
  return [];
}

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

  // Requests to apply wait here, the oldest first. Each is answered once: by a button, by
  // its run ending, or by leaving the page.
  const [confirms, setConfirms] = useState<Confirm[]>([]);
  const confirm = confirms[0] ?? null;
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
        return client.applyBundle(bundleOf(args), { answers: answersOf(args), runtime, dryRun: true });
      },
      async apply_bundle(args: unknown, { signal }) {
        const bundle = bundleOf(args);
        const answers = answersOf(args);
        const plan = await client.applyBundle(bundle, { answers, runtime, dryRun: true });
        // A run that was stopped, or a call yaaf gave up on, no longer asks.
        const ended = "The request ended before the person answered. Nothing was applied.";
        if (signal.aborted) throw new Error(ended);
        const go = await new Promise<boolean>((resolve) => {
          const entry: Confirm = {
            bundle,
            answers,
            plan,
            answer: (apply) => {
              signal.removeEventListener("abort", onAbort);
              setConfirms((list) => list.filter((c) => c !== entry));
              resolve(apply);
            },
          };
          const onAbort = () => entry.answer(false);
          signal.addEventListener("abort", onAbort);
          setConfirms((list) => [...list, entry]);
        });
        if (signal.aborted) throw new Error(ended);
        if (!go) return "The person looked at the plan and chose not to apply it. Ask what they want changed.";
        try {
          return await client.applyBundle(bundle, { answers, runtime });
        } finally {
          void qc.invalidateQueries({ queryKey: ["agents"] });
          void qc.invalidateQueries({ queryKey: qk.mcpServers });
          void qc.invalidateQueries({ queryKey: ["schedules"] });
          void qc.invalidateQueries({ queryKey: ["triggers"] });
        }
      },
    }),
    [role, runtime, qc],
  );
  // Leaving the page answers a question that is still open.
  const open = useRef<Confirm[]>([]);
  open.current = confirms;
  useEffect(() => () => open.current.forEach((c) => c.answer(false)), []);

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
                  {stepFacts(s).map((line) => (
                    <span key={line} className="block text-xs text-fg-secondary" data-testid={`assistant-confirm-facts-${s.kind}`}>
                      {line}
                    </span>
                  ))}
                  {s.detail ? <span className="block text-xs text-fg-muted">{s.detail}</span> : null}
                </li>
              ))}
            </ul>
            {confirms.length > 1 ? (
              <p className="text-xs text-fg-muted" data-testid="assistant-confirm-more">
                {confirms.length - 1 === 1 ? "One more request waits" : `${confirms.length - 1} more requests wait`} after this one.
              </p>
            ) : null}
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
