import React, { useEffect, useMemo, useRef, useState } from "react";
import { Link, useNavigate, useParams } from "@tanstack/react-router";
import type { AppliedBundle, Bundle, BundleApplyResult, HarnessName } from "@yaaf-ai/react";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { client } from "../api/client";
import { useAppliedBundles, useApplyBundle, useBundlePlan, useBundleTemplates, useWorkspace } from "../api/hooks";
import { useCan } from "../auth";
import { Button, Card, CardBody, CardHeader, Combobox, EmptyState, Field, Input, Select, Skeleton, useToast } from "../ui";
import { friendlyMessage } from "../lib/errors";
import { HARNESS_DEFAULT_MODEL } from "../lib/format";
import { ReadOnlyNotice } from "../components/app/common";
import { ProviderSetupNotice, useHarnessOptions } from "../components/app/ProviderSetup";

const STEP_VERB: Record<string, string> = { create: "Create", update: "Update", unchanged: "Keep", delete: "Delete" };
const STEP_KIND: Record<string, string> = { toolServer: "tool server", agent: "agent", schedule: "schedule", trigger: "trigger", access: "access", evals: "eval cases" };

const needText = (n: NonNullable<BundleApplyResult["needs"]>[number]) =>
  n.kind === "oauthApp"
    ? `An OAuth app for ${n.name}, then the workspace's ${n.name} account`
    : n.kind === "account"
      ? `The workspace's ${n.name} account`
      : `The workspace secret ${n.name}`;

/** An earlier setup of a template, told apart by its answers. */
const setupLabel = (b: AppliedBundle) => {
  const said = Object.values(b.answers ?? {}).filter(Boolean).join(", ");
  return said ? `the one for ${said}` : b.name;
};

/** Sets up a workspace from one of the bundles that come with yaaf, at /agents/templates/$name. */
export const TemplateSetupPage: React.FC = () => {
  const { name } = useParams({ strict: false }) as { name: string };
  const templates = useBundleTemplates();
  const template = templates.data?.find((t) => t.name === name);
  const can = useCan();
  return (
    <Page>
      <PageHeader
        title={template?.title ?? "Template"}
        description={template?.description}
        crumbs={[{ label: "Agents", to: "/agents" }, { label: "New agent", to: "/agents/new" }]}
      />
      <PageBody>
        {!can("developer") ? (
          <ReadOnlyNotice min="developer" what="that templates are set up by developers and admins" />
        ) : templates.isLoading ? (
          <Skeleton className="h-48" />
        ) : !template ? (
          <EmptyState
            title="No such template"
            description="This server doesn't have a template of that name."
            action={
              <Link to="/agents/new">
                <Button variant="secondary">Back to New agent</Button>
              </Link>
            }
          />
        ) : (
          <TemplateForm template={template} />
        )}
      </PageBody>
    </Page>
  );
};

const TemplateForm: React.FC<{ template: Bundle }> = ({ template }) => {
  const ws = useWorkspace();
  const can = useCan();
  const navigate = useNavigate();
  const toast = useToast();
  const apply = useApplyBundle();
  const questions = template.questions ?? [];
  const [answers, setAnswers] = useState<Record<string, string>>({});

  // A bundle's name identifies one setup in a workspace. A workspace that has this
  // template already gets another one under a name of its own, unless the person chooses
  // to change the one it has. Its earlier answers then fill the form.
  const applied = useAppliedBundles();
  const copies = useMemo(
    () => (applied.data ?? []).filter((b) => b.name === template.name || (b.name.startsWith(`${template.name}-`) && /^\d+$/.test(b.name.slice(template.name.length + 1)))),
    [applied.data, template.name],
  );
  // "" is another setup; a name is the setup to change or to finish.
  const [target, setTarget] = useState("");
  const copyName = useMemo(() => {
    if (!copies.some((b) => b.name === template.name)) return template.name;
    for (let n = 2; ; n++) {
      const name = `${template.name}-${n}`;
      if (!copies.some((b) => b.name === name)) return name;
    }
  }, [copies, template.name]);
  const existing = copies.find((b) => b.name === target);
  const bundle = useMemo(() => ({ ...template, name: existing ? existing.name : copyName }), [template, existing, copyName]);
  // Changing a setup starts from what it has: its answers, and its agent's harness and
  // model. The lookup counts only if nothing was chosen or picked while it ran.
  const failed = useRef("");
  const edits = useRef(0);
  const typed = useRef(false);
  const [lookingUp, setLookingUp] = useState(false);
  const loadRuntimeOf = async (b: AppliedBundle | undefined) => {
    const mine = ++edits.current;
    const first = Object.values(b?.agents ?? {})[0];
    if (!first) {
      setLookingUp(false);
      return;
    }
    setLookingUp(true);
    try {
      const rec = await client.getAgent(first.id);
      const runtime = rec.versions[rec.latestVersion]?.runtime;
      if (mine !== edits.current || !runtime?.harness || !runtime.model) return;
      touched.current = true;
      setHarness(runtime.harness);
      setModel(runtime.model);
    } catch {
      // The agent is gone. The form keeps the harness and model it shows.
    } finally {
      if (mine === edits.current) setLookingUp(false);
    }
  };
  const choose = (name: string) => {
    failed.current = ""; // a choice made since a failed try stands
    const b = copies.find((c) => c.name === name);
    setTarget(name);
    setAnswers(b?.answers ?? {});
    void loadRuntimeOf(b);
  };
  // A setup that stopped halfway is finished before another one is started: applying
  // under its name goes on from what it made. It is chosen when the page opens, and
  // never later: a list that reloads must not replace what the person typed.
  const opened = useRef(false);
  useEffect(() => {
    if (opened.current || !applied.data) return;
    opened.current = true;
    const unfinished = copies.find((b) => b.incomplete);
    if (unfinished && !typed.current) choose(unfinished.name);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [applied.data]);

  // The agents start on the workspace's harness and model, or on one that has a key.
  const harnessOpts = useHarnessOptions(ws.data?.defaultClusterId || "local");
  const [harness, setHarness] = useState<HarnessName>((ws.data?.defaultHarness as HarnessName) || "claude-agent-sdk");
  const [model, setModel] = useState(ws.data?.defaultModel || HARNESS_DEFAULT_MODEL[harness]);
  const touched = useRef(false);
  const readiness = harnessOpts.harnesses.map((h) => `${h}:${harnessOpts.ready(h)}`).join(",");
  useEffect(() => {
    if (touched.current || ws.isPending) return;
    let pick = (ws.data?.defaultHarness as HarnessName) || "claude-agent-sdk";
    let pickModel = ws.data?.defaultModel || HARNESS_DEFAULT_MODEL[pick];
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
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [ws.isPending, ws.data?.defaultHarness, ws.data?.defaultModel, harnessOpts.loaded, harnessOpts.remote, readiness]);

  const trimmed = useMemo(() => {
    const out: Record<string, string> = {};
    for (const q of questions) {
      const v = (answers[q.key] ?? "").trim();
      if (v) out[q.key] = v;
    }
    return out;
  }, [answers, questions]);
  const missing = questions.filter((q) => q.required && !q.default && !trimmed[q.key]);
  const ready = missing.length === 0 && Boolean(model.trim());

  // The plan follows the form, a moment after the last key press.
  const input = useMemo(
    () => (ready && applied.data && !lookingUp ? { bundle, answers: trimmed, runtime: { harness, model: model.trim() } } : undefined),
    [ready, applied.data, lookingUp, bundle, trimmed, harness, model],
  );
  const [settled, setSettled] = useState(input);
  useEffect(() => {
    const t = setTimeout(() => setSettled(input), 400);
    return () => clearTimeout(t);
  }, [input]);
  const plan = useBundlePlan(settled);
  const upToDate = settled === input;
  const changes = (plan.data?.steps ?? []).filter((s) => s.action !== "unchanged").length;

  useEffect(() => {
    if (!failed.current || applied.isError || !copies.some((b) => b.name === failed.current)) return;
    setTarget(failed.current);
    failed.current = "";
  }, [copies, applied.isError]);

  const submit = async () => {
    if (!input) return;
    try {
      const res = await apply.mutateAsync(input);
      const first = res.steps.find((s) => s.kind === "agent" && s.id);
      const made = res.steps.filter((s) => s.action !== "unchanged").length;
      toast({
        title: `Set up ${template.title ?? template.name}`,
        description: res.needs?.length
          ? "The agents are in dev. Finish the connections under Integrations before you try them."
          : made
            ? "The agents are in dev. Promote them to prod when they are ready."
            : "Nothing had to change.",
        tone: "success",
      });
      if (first?.id) void navigate({ to: "/agents/$agentId/build", params: { agentId: first.id }, replace: true });
      else void navigate({ to: "/agents", replace: true });
    } catch (err) {
      // What stopped halfway is on record under the name that was sent. The next press
      // finishes it, and doesn't start another setup under the next free name.
      // That also holds when the apply finished and only its answer was lost, or when the
      // list can't be read just now: the name is chosen as soon as a list has it.
      failed.current = input.bundle.name;
      void applied.refetch();
      toast({ title: "Couldn't set up the template", description: friendlyMessage(err), tone: "danger" });
    }
  };

  return (
    <div className="grid max-w-5xl gap-4 lg:grid-cols-[minmax(0,1fr)_minmax(0,22rem)]" data-testid="template-setup">
      <div className="flex flex-col gap-4">
        <Card>
          <CardHeader title="What it sets up" />
          <CardBody>
            <ul className="flex flex-col gap-1.5 text-[13px] text-fg-secondary" data-testid="template-contents">
              {template.agents.map((a) => (
                <li key={`a-${a.name}`}>
                  Agent <span className="font-medium text-fg">{a.name}</span>
                  {a.toolServers?.length ? `, with the tool servers ${a.toolServers.join(" and ")}` : ""}
                </li>
              ))}
              {(template.toolServers ?? []).map((t) => (
                <li key={`t-${t.name}`}>
                  Tool server <span className="font-medium text-fg">{t.name}</span>, added to the workspace if it isn't there
                </li>
              ))}
              {(template.schedules ?? []).map((s) => (
                <li key={`s-${s.name}`}>
                  Schedule <span className="font-medium text-fg">{s.name}</span> for {s.agent}
                  {s.enabled === false ? ", switched off" : ""}
                </li>
              ))}
              {(template.triggers ?? []).map((t) => (
                <li key={`g-${t.name}`}>
                  Trigger <span className="font-medium text-fg">{t.name}</span>, which starts {t.agent} on{" "}
                  {t.source === "github" ? "events from GitHub" : "a signed webhook"}
                  {t.enabled === false ? ", switched off" : ""}
                </li>
              ))}
            </ul>
          </CardBody>
        </Card>
        <Card>
          <CardHeader title="Your answers" description="They fill in the agents' names and instructions. You can change everything later." />
          <CardBody className="flex flex-col gap-4">
            {copies.length > 0 && (
              <Field
                label="This workspace has this template already"
                htmlFor="template-target"
                hint={
                  existing
                    ? existing.incomplete
                      ? "This setup stopped halfway. Setting it up again goes on from what it made."
                      : "The agents and schedules it set up are changed to match your answers."
                    : "Sets up new agents beside the ones you have. Nothing that exists is changed."
                }
              >
                <Select id="template-target" data-testid="template-target" value={target} onChange={(e) => choose(e.target.value)}>
                  <option value="">Set up another one</option>
                  {copies.map((b) => (
                    <option key={b.name} value={b.name}>
                      {b.incomplete ? "Finish" : "Update"} {setupLabel(b)}
                    </option>
                  ))}
                </Select>
              </Field>
            )}
            {questions.map((q) => (
              <Field key={q.key} label={q.prompt} htmlFor={`template-q-${q.key}`} hint={q.required && !q.default ? undefined : "Optional"}>
                <Input
                  id={`template-q-${q.key}`}
                  data-testid={`template-q-${q.key}`}
                  value={answers[q.key] ?? ""}
                  placeholder={q.default}
                  maxLength={200}
                  onChange={(e) => {
                    typed.current = true;
                    setAnswers((prev) => ({ ...prev, [q.key]: e.target.value }));
                  }}
                />
              </Field>
            ))}
            <div className="grid gap-4 sm:grid-cols-2">
              <Field label="Harness" htmlFor="template-harness">
                <Select
                  id="template-harness"
                  data-testid="template-harness"
                  value={harness}
                  onChange={(e) => {
                    touched.current = true;
                    edits.current++;
                    setLookingUp(false);
                    setHarness(e.target.value as HarnessName);
                    setModel(harnessOpts.defaultModel(e.target.value));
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
              <Field label="Model" htmlFor="template-model">
                <Combobox
                  id="template-model"
                  value={model}
                  onChange={(m) => {
                    touched.current = true;
                    edits.current++;
                    setLookingUp(false);
                    setModel(m);
                  }}
                  options={harnessOpts.models(harness).map((m) => ({ value: m }))}
                  allowCustom
                  mono
                />
              </Field>
            </div>
            <ProviderSetupNotice
              harness={harness}
              clusterId={ws.data?.defaultClusterId || "local"}
              onUseDemo={() => {
                touched.current = true;
                edits.current++;
                setLookingUp(false);
                setHarness("demo" as HarnessName);
                setModel("demo");
              }}
            />
          </CardBody>
        </Card>
      </div>
      <Card className="self-start">
        <CardHeader title="What will happen" />
        <CardBody className="flex flex-col gap-3 text-[13px]">
          {applied.isError ? (
            <div role="alert" className="flex flex-col items-start gap-2 text-danger" data-testid="template-applied-error">
              <p>Couldn't check whether this workspace has the template already. {friendlyMessage(applied.error)}</p>
              <Button size="sm" variant="secondary" onClick={() => void applied.refetch()}>
                Try again
              </Button>
            </div>
          ) : !ready ? (
            <p className="text-fg-muted" data-testid="template-plan-waiting">
              Answer {missing.length === 1 ? "the question" : "the questions"} to see what this sets up.
            </p>
          ) : plan.isError && upToDate ? (
            <p className="text-danger" role="alert" data-testid="template-plan-error">
              {friendlyMessage(plan.error)}
            </p>
          ) : !plan.data || !upToDate ? (
            <Skeleton className="h-20" />
          ) : (
            <>
              <ul className="flex flex-col gap-1" data-testid="template-plan">
                {plan.data.steps.map((s) => (
                  <li key={`${s.kind}-${s.name}`} className={s.action === "unchanged" ? "text-fg-muted" : "text-fg-secondary"}>
                    {STEP_VERB[s.action] ?? s.action} {s.kind === "access" || s.kind === "evals" ? "" : "the "}{STEP_KIND[s.kind] ?? s.kind}{s.kind === "access" ? ":" : ""} <span className="font-medium text-fg">{s.name}</span>
                    {s.changes?.length ? ` (${s.changes.join(", ")})` : ""}
                    {s.detail ? <span className="block text-xs text-fg-muted">{s.detail}</span> : null}
                  </li>
                ))}
              </ul>
              {plan.data.previous && (
                <p className="text-xs text-fg-muted" data-testid="template-plan-previous">
                  This changes the setup the workspace has, at version {plan.data.previous}. {changes === 0 ? "Nothing would change." : ""}
                </p>
              )}
              {plan.data.needs?.length ? (
                <div data-testid="template-needs">
                  <p className="font-medium text-fg">Still to set up before the agents can use their tools</p>
                  <ul className="mt-1 flex list-disc flex-col gap-1 pl-4 text-fg-secondary">
                    {plan.data.needs.map((n) => (
                      <li key={`${n.kind}-${n.name}-${n.toolServer}`}>{needText(n)}</li>
                    ))}
                  </ul>
                  <p className="mt-1 text-xs text-fg-muted">
                    {can("admin") ? (
                      <>
                        Do that under <Link to="/integrations">Integrations</Link>, before or after you set up the template.
                      </>
                    ) : (
                      "An admin does that under Integrations."
                    )}
                  </p>
                </div>
              ) : null}
              <p className="text-xs text-fg-muted">Agents are created in dev. End users and channels use prod, so promote them when they are ready.</p>
            </>
          )}
          <div className="flex gap-2">
            <Button
              onClick={() => void submit()}
              disabled={!input || applied.isError || !upToDate || !plan.data || apply.isPending}
              loading={apply.isPending}
              data-testid="template-apply"
            >
              {existing?.incomplete ? "Finish" : existing ? "Update" : "Set up"}
            </Button>
            <Link to="/agents/new">
              <Button variant="secondary">Back</Button>
            </Link>
          </div>
        </CardBody>
      </Card>
    </div>
  );
};
