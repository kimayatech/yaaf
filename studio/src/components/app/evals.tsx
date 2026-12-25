import React, { useEffect, useMemo, useState } from "react";
import type { AgentRecord, EvalCase, EvalRecord, EvalTarget } from "@yaaf-ai/react";
import { FlaskConical, Plus, Trash2 } from "lucide-react";
import { Link, useNavigate, useSearch } from "@tanstack/react-router";
import { useWizardClose } from "../../lib/useWizardClose";
import { activeSpecOf, useAgents, useCreateEval, useEvals } from "../../api/hooks";
import { Badge, Button, Card, EmptyState, Field, Input, Segmented, Select, Skeleton, Textarea, Wizard, useToast } from "../../ui";
import { duration, relativeTime, usd } from "../../lib/format";
import { friendlyMessage } from "../../lib/errors";
import { ErrorState, RefreshError } from "./ErrorState";
import { RoleGate, useAgentNames } from "./common";
import { useCan } from "../../auth";

export const EvalStatusBadge: React.FC<{ status: EvalRecord["status"] }> = ({ status }) => (
  <Badge tone={status === "completed" ? "success" : status === "failed" ? "danger" : "info"} dot>
    {status === "running" ? "Running" : status === "completed" ? "Completed" : "Failed"}
  </Badge>
);

export const PassRate: React.FC<{ rate: number; done: number; total: number }> = ({ rate, done, total }) => {
  const pct = Math.round(rate * 100);
  return (
    <span className="flex items-center gap-2">
      <span className="h-1.5 w-16 overflow-hidden rounded-full bg-subtle">
        <span className={pct >= 90 ? "block h-full bg-success" : pct >= 60 ? "block h-full bg-warning" : "block h-full bg-danger"} style={{ width: `${pct}%` }} />
      </span>
      <span className="tabular-nums text-fg">{done === 0 ? "—" : `${pct}%`}</span>
      {done < total && <span className="text-xs text-fg-muted">({done}/{total})</span>}
    </span>
  );
};

/** Lists evals, for one agent or the whole workspace. */
export const EvalsTable: React.FC<{ agentId?: string }> = ({ agentId }) => {
  const evals = useEvals(agentId ?? "");
  const names = useAgentNames();
  const navigate = useNavigate();
  if (evals.isPending) return <Skeleton className="h-40" />;
  if (evals.isError && !evals.data) return <ErrorState error={evals.error} what="evals" onRetry={() => void evals.refetch()} retrying={evals.isFetching} />;
  return (
    <>
      <RefreshError q={evals} what="evals" />
      <Card>
        {(evals.data?.length ?? 0) === 0 ? (
          <EmptyState
            icon={<FlaskConical />}
            title="No evals yet"
            description="An eval runs a set of test prompts against versions, environments or models and compares pass rate, latency and cost. Run one before you promote."
          />
        ) : (
          <table className="w-full text-[13px]" data-testid="evals-table">
            <thead className="border-b border-line-subtle text-left text-xs text-fg-muted">
              <tr>
                <th className="px-4 py-2 font-medium">Eval</th>
                {!agentId && <th className="px-4 py-2 font-medium">Agent</th>}
                <th className="px-4 py-2 font-medium">Status</th>
                <th className="px-4 py-2 font-medium">Targets</th>
                <th className="px-4 py-2 font-medium">Started</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-line-subtle">
              {evals.data!.map((ev) => (
                <tr
                  key={ev.id}
                  data-testid="eval-row"
                  className="cursor-pointer hover:bg-subtle"
                  onClick={() => void navigate({ to: "/evals/$evalId", params: { evalId: ev.id } })}
                >
                  <td className="px-4 py-2.5">
                    <Link to="/evals/$evalId" params={{ evalId: ev.id }} className="font-medium text-fg hover:underline" onClick={(e) => e.stopPropagation()}>
                      {ev.name || ev.id}
                    </Link>
                  </td>
                  {!agentId && <td className="px-4 py-2.5 text-fg-secondary">{names[ev.agentId] ?? ev.agentId}</td>}
                  <td className="px-4 py-2.5">
                    <EvalStatusBadge status={ev.status} />
                  </td>
                  <td className="px-4 py-2.5">
                    <div className="flex flex-col gap-1">
                      {ev.summary.map((s) => (
                        <span key={s.target} className="flex items-center gap-3 text-xs">
                          <span className="w-40 truncate text-fg-secondary">{s.label}</span>
                          <PassRate rate={s.passRate} done={s.passed + s.failed + s.errors} total={s.passed + s.failed + s.errors} />
                        </span>
                      ))}
                    </div>
                  </td>
                  <td className="px-4 py-2.5 text-xs text-fg-muted">
                    {relativeTime(ev.createdAt)}
                    {ev.completedAt ? ` · took ${duration(new Date(ev.completedAt).getTime() - new Date(ev.createdAt).getTime())}` : ""}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </Card>
    </>
  );
};

/** Per-target comparison table. */
export const EvalSummaryTable: React.FC<{ ev: EvalRecord }> = ({ ev }) => {
  const best = useMemo(() => Math.max(...ev.summary.map((s) => s.passRate)), [ev.summary]);
  const uniqueBest = useMemo(() => ev.summary.filter((s) => s.passRate === best).length === 1, [ev.summary, best]);
  return (
    <Card>
      <table className="w-full text-[13px]" data-testid="eval-summary">
        <thead className="border-b border-line-subtle text-left text-xs text-fg-muted">
          <tr>
            <th className="px-4 py-2 font-medium">Target</th>
            <th className="px-4 py-2 font-medium">Harness · model</th>
            <th className="px-4 py-2 font-medium">Pass rate</th>
            <th className="px-4 py-2 font-medium">Passed / failed / errors</th>
            <th className="px-4 py-2 text-right font-medium">Avg latency</th>
            <th className="px-4 py-2 text-right font-medium">p95</th>
            <th className="px-4 py-2 text-right font-medium">Tokens</th>
            <th className="px-4 py-2 text-right font-medium">Cost</th>
          </tr>
        </thead>
        <tbody className="divide-y divide-line-subtle">
          {ev.summary.map((s) => {
            const done = s.passed + s.failed + s.errors;
            return (
              <tr key={s.target}>
                <td className="px-4 py-2.5 font-medium text-fg">
                  {s.label}
                  {ev.summary.length > 1 && done > 0 && uniqueBest && s.passRate === best && ev.status === "completed" && (
                    <Badge tone="success" className="ml-2">
                      Best
                    </Badge>
                  )}
                </td>
                <td className="px-4 py-2.5 font-mono text-xs text-fg-secondary">
                  v{s.version} · {s.harness} · {s.model}
                </td>
                <td className="px-4 py-2.5">
                  <PassRate rate={s.passRate} done={done} total={ev.cases?.length ?? done} />
                </td>
                <td className="px-4 py-2.5 tabular-nums text-fg-secondary">
                  <span className="text-success">{s.passed}</span> / <span className="text-danger">{s.failed}</span> / <span>{s.errors}</span>
                </td>
                <td className="px-4 py-2.5 text-right tabular-nums">{done ? duration(s.avgLatencyMs) : "—"}</td>
                <td className="px-4 py-2.5 text-right tabular-nums">{done ? duration(s.p95LatencyMs) : "—"}</td>
                <td className="px-4 py-2.5 text-right tabular-nums">{(s.inputTokens + s.outputTokens).toLocaleString()}</td>
                <td className="px-4 py-2.5 text-right tabular-nums">{usd(s.costUsd)}</td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </Card>
  );
};

type CaseRow = { name: string; input: string; contains: string; notContains: string; regex: string; maxLatencyMs: string };
const emptyCase = (): CaseRow => ({ name: "", input: "", contains: "", notContains: "", regex: "", maxLatencyMs: "" });
const splitList = (s: string) =>
  s
    .split(",")
    .map((x) => x.trim())
    .filter(Boolean);

/**
 * "Max seconds" as whole milliseconds. Empty is no check (undefined); anything
 * that isn't a finite number above 0 (or rounds to 0 ms) is null.
 */
function maxSecondsToMs(v: string): number | undefined | null {
  if (!v.trim()) return undefined;
  const secs = Number(v.trim());
  if (!Number.isFinite(secs) || secs <= 0) return null;
  // 1.15 * 1000 is 1149.9999999999998; the API takes whole milliseconds.
  const ms = Math.round(secs * 1000);
  return ms > 0 ? ms : null;
}

function rowsToCases(rows: CaseRow[]): EvalCase[] {
  return rows
    .filter((r) => r.input.trim())
    .map((r) => ({
      name: r.name.trim() || undefined,
      input: r.input.trim(),
      expect: {
        contains: splitList(r.contains).length ? splitList(r.contains) : undefined,
        notContains: splitList(r.notContains).length ? splitList(r.notContains) : undefined,
        regex: r.regex.trim() || undefined,
        maxLatencyMs: maxSecondsToMs(r.maxLatencyMs) ?? undefined,
      },
    }));
}

type TargetRow = { kind: "env" | "version"; env: "dev" | "prod"; version: string; model: string };

function targetLabel(t: TargetRow) {
  const base = t.kind === "env" ? t.env : `v${t.version}`;
  return t.model.trim() ? `${base} · ${t.model.trim()}` : base;
}

/** Opens the "New eval" wizard, optionally for one agent. */
export const NewEvalButton: React.FC<{ agentId?: string }> = ({ agentId }) => (
  <RoleGate min="developer">
    <Button variant="primary" asChild data-testid="new-eval-btn">
      <Link to="/evals/new" search={{ agentId }}>
        <Plus /> New eval
      </Link>
    </Button>
  </RoleGate>
);

const EVAL_STEPS = [
  { id: "agent", title: "Agent", hint: "What to test" },
  { id: "cases", title: "Test cases", hint: "Prompts and checks" },
  { id: "targets", title: "Compare", hint: "Versions, envs, models" },
  { id: "review", title: "Review", hint: "Check and run" },
];

const EVAL_HELP: Record<string, string> = {
  agent: "Evals run an agent's prompts and check the replies. Name it so you can find it in the list later.",
  cases: "Each case is a prompt and what a passing reply must (or must not) contain. Paste the same JSON file that yaaf eval reads in CI.",
  targets: "Each case runs on a fresh thread for every target. Compare up to four versions, environments or models side by side.",
  review: "Tool calls that need approval are denied during evals. Runs count toward usage and the monthly budget.",
};

/** Full-page "New eval" wizard at /evals/new?agentId=. */
export const NewEvalPage: React.FC = () => {
  const search = useSearch({ strict: false }) as { agentId?: string };
  const agents = useAgents();
  const close = useWizardClose(search.agentId ? `/agents/${encodeURIComponent(search.agentId)}/evals` : "/evals");
  const [agentId, setAgentId] = useState(search.agentId ?? "");
  const wanted = agents.data?.find((a) => a.id === agentId);
  // An unknown id (archived, deleted or a stale link) falls back to the first agent, with a note.
  const missing = Boolean(agentId) && !!agents.data && !wanted;
  const agent = wanted ?? agents.data?.[0];
  const can = useCan();
  const create = useCreateEval();
  const toast = useToast();
  const navigate = useNavigate();
  const [step, setStep] = useState(search.agentId ? 1 : 0);
  // A link to an agent that isn't in the list starts on the agent step instead.
  useEffect(() => {
    if (missing) setStep(0);
  }, [missing]);
  const [visited, setVisited] = useState<number[]>(search.agentId ? [0, 1] : [0]);
  const [name, setName] = useState("");
  const [mode, setMode] = useState<"form" | "json">("form");
  const [rows, setRows] = useState<CaseRow[]>([emptyCase()]);
  const [json, setJson] = useState("");
  const hasProd = (agent?.environments?.prod ?? 0) > 0;
  const [targetsByAgent, setTargetsByAgent] = useState<Record<string, TargetRow[]>>({});
  const defaultTargets: TargetRow[] = hasProd
    ? [
        { kind: "env", env: "prod", version: "", model: "" },
        { kind: "env", env: "dev", version: "", model: "" },
      ]
    : [{ kind: "env", env: "dev", version: "", model: "" }];
  const targets = (agent && targetsByAgent[agent.id]) || defaultTargets;
  const setTargets = (fn: (t: TargetRow[]) => TargetRow[]) => agent && setTargetsByAgent((m) => ({ ...m, [agent.id]: fn(targets) }));
  const versions = Object.keys(agent?.versions ?? {})
    .map(Number)
    .sort((a, b) => b - a);

  let cases: EvalCase[] = [];
  let jsonError = "";
  // Rows with a prompt whose "Max seconds" can't be used.
  const badLatencyRows = mode === "form" ? rows.flatMap((r, i) => (r.input.trim() && maxSecondsToMs(r.maxLatencyMs) === null ? [i] : [])) : [];
  if (mode === "form") cases = rowsToCases(rows);
  else if (json.trim()) {
    try {
      const parsed = JSON.parse(json);
      const list: unknown = Array.isArray(parsed) ? parsed : parsed?.cases;
      if (!Array.isArray(list)) throw new Error('Expected an array of cases or {"cases": [...]}');
      list.forEach((c, i) => {
        const where = `Case ${i + 1}`;
        if (!c || typeof c !== "object") throw new Error(`${where} is not an object.`);
        const { input, name, expect } = c as Record<string, unknown>;
        if (typeof input !== "string" || !input.trim()) throw new Error(`${where} needs an "input" string.`);
        if (name !== undefined && typeof name !== "string") throw new Error(`${where}: "name" must be a string.`);
        if (expect !== undefined) {
          if (!expect || typeof expect !== "object") throw new Error(`${where}: "expect" must be an object.`);
          const e = expect as Record<string, unknown>;
          for (const k of ["contains", "notContains"]) {
            if (e[k] !== undefined && !(Array.isArray(e[k]) && (e[k] as unknown[]).every((x) => typeof x === "string"))) {
              throw new Error(`${where}: "${k}" must be a list of strings.`);
            }
          }
          if (e.regex !== undefined && typeof e.regex !== "string") throw new Error(`${where}: "regex" must be a string.`);
          if (e.maxLatencyMs !== undefined && !(typeof e.maxLatencyMs === "number" && Number.isInteger(e.maxLatencyMs) && e.maxLatencyMs >= 0)) {
            throw new Error(`${where}: "maxLatencyMs" must be a whole number of milliseconds, 0 or more.`);
          }
        }
      });
      cases = list as EvalCase[];
    } catch (e) {
      jsonError = e instanceof Error ? e.message : String(e);
      cases = [];
    }
  }

  const casesValid = cases.length > 0 && !jsonError && badLatencyRows.length === 0;
  const targetsValid = targets.length > 0 && !targets.some((t) => t.kind === "version" && !t.version);
  const stepId = EVAL_STEPS[step].id;
  const canContinue = stepId === "agent" ? !!agent : stepId === "cases" ? casesValid : stepId === "targets" ? targetsValid : casesValid && targetsValid && !!agent;
  const reachable = !agent ? 0 : !casesValid ? 1 : EVAL_STEPS.length - 1;
  const goTo = (i: number) => {
    setStep(i);
    setVisited((v) => (v.includes(i) ? v : [...v, i]));
  };

  const submit = () => {
    if (!agent) return;
    const evalTargets: EvalTarget[] = targets.map((t) => ({
      label: targetLabel(t),
      ...(t.kind === "env" ? { environment: t.env } : { version: Number(t.version) }),
      ...(t.model.trim() ? { model: t.model.trim() } : {}),
    }));
    create.mutate(
      { agentId: agent.id, name: name.trim() || undefined, cases, targets: evalTargets },
      {
        onSuccess: (ev) => void navigate({ to: "/evals/$evalId", params: { evalId: ev.id }, replace: true }),
        onError: (err) => toast({ title: "Couldn't start eval", description: friendlyMessage(err), tone: "danger" }),
      },
    );
  };

  const setRow = (i: number, patch: Partial<CaseRow>) => setRows((rs) => rs.map((r, j) => (j === i ? { ...r, ...patch } : r)));
  const setTarget = (i: number, patch: Partial<TargetRow>) => setTargets((ts) => ts.map((t, j) => (j === i ? { ...t, ...patch } : t)));
  const agentName = (a: AgentRecord) => activeSpecOf(a)?.metadata?.name || a.id;
  const runs = cases.length * targets.length;

  return (
    <Wizard
      title="New eval"
      steps={EVAL_STEPS}
      step={step}
      onStepChange={goTo}
      reachable={reachable}
      completed={visited.filter((i) => (i !== 0 || !!agent) && (i !== 1 || casesValid) && (i !== 2 || targetsValid))}
      canContinue={canContinue}
      allowed={can("developer")}
      deniedMessage="Running evals needs the Developer role."
      onClose={close}
      dirty={Boolean(name || json || rows.some((r) => r.input))}
      finishLabel={`Run ${cases.length} case${cases.length === 1 ? "" : "s"} × ${targets.length} target${targets.length === 1 ? "" : "s"}`}
      onFinish={submit}
      finishing={create.isPending}
      finishTestId="start-eval-btn"
      description={EVAL_HELP[stepId]}
      data-testid="new-eval-wizard"
      aside={
        stepId !== "review" ? (
          <Card className="p-4">
            <dl className="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-2 text-[13px]">
              <dt className="text-fg-muted">Agent</dt>
              <dd className="text-fg">{agent ? agentName(agent) : "—"}</dd>
              <dt className="text-fg-muted">Cases</dt>
              <dd className="text-fg">{cases.length}</dd>
              <dt className="text-fg-muted">Targets</dt>
              <dd className="text-fg">{targets.map(targetLabel).join(", ")}</dd>
              <dt className="text-fg-muted">Runs</dt>
              <dd className="text-fg">{runs}</dd>
            </dl>
          </Card>
        ) : undefined
      }
    >
      {stepId === "agent" && (
        <>
          <Field label="Agent" htmlFor="eval-agent">
            <Select id="eval-agent" value={agent?.id ?? ""} onChange={(e) => setAgentId(e.target.value)} data-testid="eval-agent">
              {(agents.data ?? []).map((a) => (
                <option key={a.id} value={a.id}>
                  {agentName(a)}
                </option>
              ))}
            </Select>
          </Field>
          {!agents.isPending && (agents.data?.length ?? 0) === 0 && <p className="text-xs text-danger">Create an agent first.</p>}
          {missing && <p className="text-xs text-warning" data-testid="eval-agent-missing">The linked agent isn't available (it may be archived). Pick another.</p>}
          <Field label="Name" htmlFor="eval-name" hint="Optional.">
            <Input id="eval-name" placeholder="Refund policy regression" value={name} onChange={(e) => setName(e.target.value)} data-testid="eval-name" />
          </Field>
        </>
      )}

      {stepId === "cases" && (
        <>
          <Segmented
            label="How to enter cases"
            value={mode}
            onChange={(v) => setMode(v as "form" | "json")}
            options={[
              { value: "form", label: "Write cases" },
              { value: "json", label: "Paste JSON" },
            ]}
            data-testid="eval-case-mode"
          />
          {mode === "json" ? (
            <Field label="Cases (the same file yaaf eval reads)" htmlFor="eval-json" hint={jsonError || `${cases.length} case${cases.length === 1 ? "" : "s"}`}>
              <Textarea
                id="eval-json"
                rows={16}
                className="font-mono text-xs"
                data-testid="eval-json"
                placeholder={'{"cases": [{"name": "refunds", "input": "Can I get a refund after 40 days?", "expect": {"contains": ["30 days"]}}]}'}
                value={json}
                onChange={(e) => setJson(e.target.value)}
              />
            </Field>
          ) : (
            <>
              {rows.map((r, i) => (
                <Card key={i} className="flex flex-col gap-3 p-4" data-testid="eval-case-row">
                  <div className="flex items-center justify-between">
                    <span className="text-xs font-semibold text-fg">Case {i + 1}</span>
                    {rows.length > 1 && (
                      <Button size="sm" variant="ghost" aria-label="Remove case" onClick={() => setRows((rs) => rs.filter((_, j) => j !== i))}>
                        <Trash2 />
                      </Button>
                    )}
                  </div>
                  <Field label="Prompt" htmlFor={`eval-input-${i}`}>
                    <Textarea id={`eval-input-${i}`} rows={2} placeholder="Can I get a refund after 40 days?" value={r.input} onChange={(e) => setRow(i, { input: e.target.value })} data-testid="eval-case-input" />
                  </Field>
                  <div className="grid gap-3 sm:grid-cols-2">
                    <Field label="Must contain" htmlFor={`eval-contains-${i}`} hint="Comma separated, all must appear.">
                      <Input id={`eval-contains-${i}`} placeholder="30 days" value={r.contains} onChange={(e) => setRow(i, { contains: e.target.value })} data-testid="eval-case-contains" />
                    </Field>
                    <Field label="Must not contain" htmlFor={`eval-not-${i}`}>
                      <Input id={`eval-not-${i}`} value={r.notContains} onChange={(e) => setRow(i, { notContains: e.target.value })} />
                    </Field>
                    <Field label="Matches regex" htmlFor={`eval-regex-${i}`}>
                      <Input id={`eval-regex-${i}`} className="font-mono text-xs" value={r.regex} onChange={(e) => setRow(i, { regex: e.target.value })} />
                    </Field>
                    <Field
                      label="Max seconds"
                      htmlFor={`eval-max-${i}`}
                      error={r.maxLatencyMs.trim() && maxSecondsToMs(r.maxLatencyMs) === null ? "Enter a number of seconds above 0, such as 1.5." : undefined}
                    >
                      <Input
                        id={`eval-max-${i}`}
                        inputMode="decimal"
                        value={r.maxLatencyMs}
                        aria-invalid={(r.maxLatencyMs.trim() && maxSecondsToMs(r.maxLatencyMs) === null) || undefined}
                        onChange={(e) => setRow(i, { maxLatencyMs: e.target.value })}
                        data-testid="eval-case-max-seconds"
                      />
                    </Field>
                    <Field label="Case name" htmlFor={`eval-cname-${i}`} hint="Optional.">
                      <Input id={`eval-cname-${i}`} placeholder={`Case ${i + 1}`} value={r.name} onChange={(e) => setRow(i, { name: e.target.value })} />
                    </Field>
                  </div>
                </Card>
              ))}
              <Button size="sm" className="self-start" onClick={() => setRows((rs) => [...rs, emptyCase()])} data-testid="add-eval-case">
                <Plus /> Add case
              </Button>
            </>
          )}
        </>
      )}

      {stepId === "targets" && (
        <>
          {targets.map((t, i) => (
            <Card key={i} className="flex flex-wrap items-end gap-3 p-4" data-testid="eval-target-row">
              <Field label="Run on" htmlFor={`eval-tkind-${i}`}>
                <Select
                  id={`eval-tkind-${i}`}
                  className="w-44"
                  value={t.kind === "env" ? `env:${t.env}` : "version"}
                  onChange={(e) =>
                    e.target.value === "version"
                      ? setTarget(i, { kind: "version", version: t.version || String(versions[0] ?? 1) })
                      : setTarget(i, { kind: "env", env: e.target.value.slice(4) as "dev" | "prod" })
                  }
                >
                  <option value="env:dev">dev</option>
                  <option value="env:prod" disabled={!hasProd}>
                    prod{hasProd ? "" : " (not deployed)"}
                  </option>
                  <option value="version">A version</option>
                </Select>
              </Field>
              {t.kind === "version" && (
                <Field label="Version" htmlFor={`eval-tver-${i}`}>
                  <Select id={`eval-tver-${i}`} className="w-24" value={t.version} onChange={(e) => setTarget(i, { version: e.target.value })}>
                    {versions.map((v) => (
                      <option key={v} value={v}>
                        v{v}
                      </option>
                    ))}
                  </Select>
                </Field>
              )}
              <Field label="Model" htmlFor={`eval-tmodel-${i}`} hint="Empty keeps the version's model.">
                <Input id={`eval-tmodel-${i}`} className="w-64 font-mono text-xs" placeholder="Same model" value={t.model} onChange={(e) => setTarget(i, { model: e.target.value })} />
              </Field>
              {targets.length > 1 && (
                <Button size="sm" variant="ghost" className="ml-auto" aria-label="Remove target" onClick={() => setTargets((ts) => ts.filter((_, j) => j !== i))}>
                  <Trash2 />
                </Button>
              )}
            </Card>
          ))}
          <Button
            size="sm"
            className="self-start"
            disabled={targets.length >= 4}
            onClick={() => setTargets((ts) => [...ts, { kind: "version", env: "dev", version: String(versions[0] ?? 1), model: "" }])}
            data-testid="add-eval-target"
          >
            <Plus /> Add target
          </Button>
        </>
      )}

      {stepId === "review" && (
        <Card data-testid="eval-review">
          <table className="w-full text-[13px]">
            <thead className="border-b border-line-subtle text-left text-xs text-fg-muted">
              <tr>
                <th className="px-4 py-2 font-medium">Case</th>
                <th className="px-4 py-2 font-medium">Checks</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-line-subtle">
              {cases.map((c, i) => {
                const checks = [
                  ...(c.expect?.contains ?? []).map((x) => `contains "${x}"`),
                  ...(c.expect?.notContains ?? []).map((x) => `not "${x}"`),
                  ...(c.expect?.regex ? [`matches /${c.expect.regex}/`] : []),
                  ...(c.expect?.maxLatencyMs ? [`under ${c.expect.maxLatencyMs / 1000}s`] : []),
                ];
                return (
                  <tr key={i}>
                    <td className="px-4 py-2.5">
                      <div className="font-medium text-fg">{c.name || `Case ${i + 1}`}</div>
                      <div className="line-clamp-2 text-xs text-fg-muted">{c.input}</div>
                    </td>
                    <td className="px-4 py-2.5 text-xs text-fg-secondary">{checks.length ? checks.join(", ") : "Any reply passes"}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
          <div className="border-t border-line-subtle px-4 py-3 text-xs text-fg-muted">
            {runs} run{runs === 1 ? "" : "s"} on {agent ? agentName(agent) : "—"}: {targets.map(targetLabel).join(" vs ")}
          </div>
        </Card>
      )}
    </Wizard>
  );
};
