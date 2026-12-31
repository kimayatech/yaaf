import React, { useMemo, useState } from "react";
import { ArrowRight, Clock, Plus, Rocket, RotateCcw, Trash2 } from "lucide-react";
import { useCreateSchedule, useDeleteSchedule, useJobs, usePromote, useSchedules, useToggleSchedule } from "../../api/hooks";
import { useCan } from "../../auth";
import {
  Badge,
  EnvBadge,
  Button,
  Card,
  CardHeader,
  DataTable,
  Dialog,
  DialogContent,
  EmptyState,
  Field,
  HarnessBadge,
  Input,
  Select,
  Switch,
  Textarea,
  useToast,
  type ColumnDef,
} from "../../ui";
import type { Deployment } from "@yaaf-ai/react";
import { dateTime, relativeTime } from "../../lib/format";
import { RoleGate } from "../../components/app/common";
import { SpecChanges } from "../../components/app/SpecChanges";
import { UnavailableHelpersNotice } from "../../components/app/helpers";
import { friendlyMessage } from "../../lib/errors";
import { useAgentWorkspace } from "./context";
import { TriggersSection } from "./Triggers";

const ENVS = [
  { id: "dev", label: "Development", description: "Internal testing. Safe to change often." },
  { id: "prod", label: "Production", description: "Serves your users, Slack and Teams." },
] as const;

export const DeployTab: React.FC = () => {
  const { agent } = useAgentWorkspace();
  const [promote, setPromote] = useState<{ env: string; version: number } | null>(null);
  const history = useMemo(() => [...(agent.deployments ?? [])].reverse(), [agent.deployments]);

  const lastDeploy = (env: string) => history.find((d) => d.environment === env);

  const columns = useMemo<ColumnDef<Deployment>[]>(
    () => [
      { id: "at", header: "When", accessorKey: "at", cell: ({ getValue }) => <span title={dateTime(getValue<string>())}>{relativeTime(getValue<string>())}</span> },
      {
        id: "env",
        header: "Environment",
        accessorKey: "environment",
        cell: ({ getValue }) => <EnvBadge env={getValue<string>()} />,
      },
      {
        id: "change",
        header: "Change",
        cell: ({ row }) => (
          <span className="font-mono text-xs">
            {row.original.fromVersion ? `v${row.original.fromVersion}` : "—"} → v{row.original.version}
            {row.original.fromVersion > row.original.version && (
              <Badge tone="warning" className="ml-2">
                Rollback
              </Badge>
            )}
          </span>
        ),
      },
      { id: "actor", header: "By", accessorKey: "actor", cell: ({ getValue }) => <span className="text-fg-secondary">{getValue<string>() || "—"}</span> },
      { id: "note", header: "Note", accessorKey: "note", enableSorting: false, cell: ({ getValue }) => <span className="text-fg-secondary">{getValue<string>() || "—"}</span> },
    ],
    [],
  );

  return (
    <div className="h-full overflow-y-auto">
      <div className="mx-auto flex max-w-7xl flex-col gap-6 px-6 py-6">
        <div className="grid items-stretch gap-4 md:grid-cols-[1fr_auto_1fr]">
          {ENVS.map((env, i) => {
            const current = agent.environments?.[env.id];
            const spec = current ? agent.versions[String(current)] : undefined;
            const last = lastDeploy(env.id);
            const candidate = env.id === "dev" ? agent.latestVersion : agent.environments?.dev ?? agent.latestVersion;
            return (
              <React.Fragment key={env.id}>
                {i > 0 && (
                  <div className="hidden items-center justify-center text-fg-disabled md:flex">
                    <ArrowRight className="size-5" />
                  </div>
                )}
                <Card className="flex flex-col" data-testid={`env-card-${env.id}`}>
                  <CardHeader
                    title={
                      <span className="flex items-center gap-2">
                        {env.label}
                        <EnvBadge env={env.id} />
                      </span>
                    }
                    description={env.description}
                  />
                  <div className="flex flex-1 flex-col gap-3 px-4 pb-4">
                    {spec ? (
                      <div className="flex flex-col gap-2 rounded-sm border border-line-subtle bg-subtle p-3">
                        <div className="flex items-center gap-2">
                          <span className="font-mono text-lg font-semibold text-fg">v{current}</span>
                          {current === agent.latestVersion ? <Badge>Latest</Badge> : <Badge>{agent.latestVersion - current!} behind</Badge>}
                        </div>
                        <div className="flex items-center gap-2 text-xs text-fg-muted">
                          <HarnessBadge harness={spec.runtime.harness} />
                          <span className="font-mono">{spec.runtime.model}</span>
                        </div>
                        {last && (
                          <span className="text-xs text-fg-muted">
                            Deployed {relativeTime(last.at)}
                            {last.actor ? ` by ${last.actor}` : ""}
                          </span>
                        )}
                      </div>
                    ) : (
                      <div className="rounded-sm border border-dashed border-line p-3 text-[13px] text-fg-muted">Nothing deployed yet.</div>
                    )}
                    {env.id === "prod" && <UnavailableHelpersNotice spec={spec} />}
                    <div className="mt-auto flex flex-wrap gap-2">
                      {/* Production changes what end users get: admins only. Dev is for developers and up. */}
                      <RoleGate min={env.id === "prod" ? "admin" : "developer"}>
                        <Button
                          variant={env.id === "prod" ? "primary" : "secondary"}
                          disabled={current === candidate}
                          onClick={() => setPromote({ env: env.id, version: candidate })}
                          data-testid={`promote-${env.id}-btn`}
                        >
                          <Rocket /> {env.id === "prod" ? `Promote v${candidate} to prod` : `Deploy v${candidate} to dev`}
                        </Button>
                      </RoleGate>
                      {current && current > 1 && (
                        <RoleGate min={env.id === "prod" ? "admin" : "developer"}>
                          <Button variant="ghost" onClick={() => setPromote({ env: env.id, version: current - 1 })} data-testid={`rollback-${env.id}-btn`}>
                            <RotateCcw /> Roll back
                          </Button>
                        </RoleGate>
                      )}
                    </div>
                  </div>
                </Card>
              </React.Fragment>
            );
          })}
        </div>

        <section className="flex flex-col gap-3">
          <h2 className="text-sm font-semibold text-fg">Deployment history</h2>
          <DataTable
            aria-label="Deployment history"
            columns={columns}
            data={history}
            columnPicker={false}
            initialSorting={[{ id: "at", desc: true }]}
            empty={<EmptyState icon={<Rocket />} title="No promotions yet" description="Publishing moves dev by itself. Promotions and rollbacks are listed here." />}
          />
        </section>

        <TriggersSection agentId={agent.id} inProd={!!agent.environments?.prod} />
        <SchedulesAndJobsSection agentId={agent.id} inProd={!!agent.environments?.prod} />
      </div>
      <PromoteDialog state={promote} onClose={() => setPromote(null)} />
    </div>
  );
};

const SchedulesAndJobsSection: React.FC<{ agentId: string; inProd: boolean }> = ({ agentId, inProd }) => {
  const schedules = useSchedules(agentId);
  const jobsQuery = useJobs();
  const createSchedule = useCreateSchedule();
  const toggleSchedule = useToggleSchedule();
  const deleteSchedule = useDeleteSchedule();
  const toast = useToast();
  const can = useCan();
  const [open, setOpen] = useState(false);
  const [name, setName] = useState("");
  const [cronExpr, setCronExpr] = useState("0 * * * *");
  const [prompt, setPrompt] = useState("");
  const [env, setEnv] = useState("prod");

  const agentJobs = useMemo(
    () => (jobsQuery.data ?? []).filter((j) => j.agentId === agentId).slice(0, 10),
    [jobsQuery.data, agentId],
  );

  const submitSchedule = () => {
    createSchedule.mutate(
      {
        agentId,
        name: name.trim() || undefined,
        cronExpr: cronExpr.trim(),
        prompt: prompt.trim(),
        environment: env || undefined,
        enabled: true,
      },
      {
        onSuccess: () => {
          toast({ title: "Schedule created", tone: "success" });
          setName("");
          setPrompt("");
          setCronExpr("0 * * * *");
          setOpen(false);
        },
        onError: (e) => toast({ title: "Couldn't create schedule", description: friendlyMessage(e), tone: "danger" }),
      },
    );
  };

  return (
    <section className="flex flex-col gap-4" data-testid="schedules-section">
      <div className="flex items-center justify-between gap-3">
        <div>
          <h2 className="text-sm font-semibold text-fg">Schedules and background jobs</h2>
          <p className="text-xs text-fg-muted">
            Run this agent on a schedule: a five-field cron expression in UTC, or an interval (<span className="font-mono">@hourly</span>,{" "}
            <span className="font-mono">@every 15m</span>).
          </p>
        </div>
        <RoleGate min="developer">
          <Button size="sm" onClick={() => setOpen(true)} data-testid="new-schedule-btn">
            <Plus /> New schedule
          </Button>
        </RoleGate>
      </div>

      <Card>
        <div className="divide-y divide-line-subtle">
          {(schedules.data ?? []).length === 0 ? (
            <EmptyState
              icon={<Clock />}
              title="No schedules yet"
              description="Add a schedule to run this agent in the background."
              className="py-8"
            />
          ) : (
            (schedules.data ?? []).map((sc) => (
              <div key={sc.id} className="flex flex-wrap items-center justify-between gap-3 px-4 py-3" data-testid={`schedule-row-${sc.id}`}>
                <div className="min-w-0 flex-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="text-[13px] font-medium text-fg">{sc.name}</span>
                    <Badge tone="neutral" className="font-mono">{sc.cronExpr}</Badge>
                    {sc.environment && <EnvBadge env={sc.environment} />}
                    {!sc.enabled && <Badge>Paused</Badge>}
                    {sc.environment === "prod" && !inProd && (
                      <Badge tone="warning" title="Its runs fail until a version of this agent is in prod." data-testid={`schedule-blocked-${sc.id}`}>
                        Nothing in prod to run
                      </Badge>
                    )}
                  </div>
                  <p className="mt-0.5 truncate text-xs text-fg-secondary">{sc.prompt}</p>
                  <p className="mt-0.5 text-[11px] text-fg-muted">
                    Next run: {sc.nextRunAt ? dateTime(sc.nextRunAt) : "—"}
                    {sc.lastJobId ? ` · Last job: ${sc.lastJobId}` : ""}
                  </p>
                </div>
                <div className="flex items-center gap-2">
                  <Switch
                    aria-label={`Toggle schedule ${sc.name}`}
                    checked={sc.enabled}
                    disabled={!can("developer") || toggleSchedule.isPending}
                    onCheckedChange={(enabled) =>
                      toggleSchedule.mutate(
                        { id: sc.id, enabled },
                        { onError: (e) => toast({ title: "Update failed", description: friendlyMessage(e), tone: "danger" }) },
                      )
                    }
                  />
                  {can("developer") && (
                    <Button
                      size="sm"
                      variant="ghost"
                      aria-label={`Delete schedule ${sc.name}`}
                      data-testid={`delete-schedule-${sc.id}`}
                      onClick={() =>
                        deleteSchedule.mutate(sc.id, {
                          onSuccess: () => toast({ title: "Schedule deleted", tone: "success" }),
                          onError: (e) => toast({ title: "Delete failed", description: friendlyMessage(e), tone: "danger" }),
                        })
                      }
                    >
                      <Trash2 className="size-3.5" />
                    </Button>
                  )}
                </div>
              </div>
            ))
          )}
        </div>
      </Card>

      {agentJobs.length > 0 && (
        <Card>
          <CardHeader title="Recent background jobs" description="Each attempt and its status." />
          <div className="divide-y divide-line-subtle">
            {agentJobs.map((j) => (
              <div key={j.id} className="flex flex-wrap items-center justify-between gap-2 px-4 py-2.5 text-xs">
                <div className="flex items-center gap-2">
                  <span className="font-mono text-fg-secondary">{j.id}</span>
                  <Badge
                    tone={
                      j.status === "completed"
                        ? "success"
                        : j.status === "dead_letter"
                          ? "danger"
                          : j.status === "running"
                            ? "info"
                            : "neutral"
                    }
                  >
                    {j.status}
                  </Badge>
                  <span className="text-fg-muted">
                    attempts {j.attempts}/{j.maxAttempts}
                  </span>
                </div>
                <span className="truncate text-fg-secondary">{j.lastError || j.prompt}</span>
              </div>
            ))}
          </div>
        </Card>
      )}

      <Dialog open={open} onOpenChange={(o) => !o && setOpen(false)}>
        <DialogContent
          title="New schedule"
          description="Runs this agent in the background. Times are in UTC."
          data-testid="new-schedule-dialog"
          footer={
            <>
              <Button onClick={() => setOpen(false)}>Cancel</Button>
              <Button
                variant="primary"
                disabled={!cronExpr.trim() || !prompt.trim()}
                loading={createSchedule.isPending}
                onClick={submitSchedule}
                data-testid="save-schedule-btn"
              >
                Create schedule
              </Button>
            </>
          }
        >
          <div className="flex flex-col gap-3">
            <Field label="Name" htmlFor="sched-name">
              <Input id="sched-name" data-testid="schedule-name-input" value={name} onChange={(e) => setName(e.target.value)} placeholder="Hourly ops digest" />
            </Field>
            <div className="grid gap-3 md:grid-cols-2">
              <Field label="Cron expression" htmlFor="sched-cron" hint="e.g. */15 * * * *, @hourly, @daily, @every 5m">
                <Input id="sched-cron" data-testid="schedule-cron-input" className="font-mono" value={cronExpr} onChange={(e) => setCronExpr(e.target.value)} />
              </Field>
              <Field
                label="Environment"
                htmlFor="sched-env"
                hint={env === "prod" && !inProd ? "This agent isn't in prod yet. Runs fail until a version is promoted." : undefined}
              >
                <Select id="sched-env" value={env} onChange={(e) => setEnv(e.target.value)}>
                  <option value="prod">prod</option>
                  <option value="dev">dev</option>
                  <option value="">latest draft</option>
                </Select>
              </Field>
            </div>
            <Field label="Prompt" htmlFor="sched-prompt">
              <Textarea id="sched-prompt" data-testid="schedule-prompt-input" rows={3} value={prompt} onChange={(e) => setPrompt(e.target.value)} placeholder="Summarize open incidents and post to Slack." />
            </Field>
          </div>
        </DialogContent>
      </Dialog>
    </section>
  );
};

const PromoteDialog: React.FC<{ state: { env: string; version: number } | null; onClose: () => void }> = ({ state, onClose }) => {
  const { agent, published } = useAgentWorkspace();
  const promote = usePromote(agent.id);
  const toast = useToast();
  const can = useCan();
  const [version, setVersion] = useState<number | null>(null);
  const [note, setNote] = useState("");
  const [typed, setTyped] = useState("");
  const env = state?.env ?? "dev";
  const isProd = env === "prod";
  const v = version ?? state?.version ?? agent.latestVersion;
  const current = agent.environments?.[env];
  const versions = Object.keys(agent.versions).map(Number).sort((a, b) => b - a);
  const agentName = published?.metadata?.name || agent.id;
  const rollback = current !== undefined && v < current;

  // A release note is always required; production also needs the agent name (or "prod") typed.
  const noteOk = note.trim().length > 0;
  const typedOk = !isProd || typed.trim() === agentName || typed.trim() === "prod";
  const allowed = can(isProd ? "admin" : "developer");
  const ready = noteOk && typedOk && allowed && v !== current;

  const close = () => {
    setVersion(null);
    setNote("");
    setTyped("");
    onClose();
  };
  const submit = () => {
    if (!ready) return;
    promote.mutate(
      { env, version: v, note: note.trim() },
      {
        onSuccess: (rec) => {
          toast({ title: `v${v} is live in ${env}`, description: rec.warnings?.join(" "), tone: "success" });
          close();
        },
        onError: (e) => toast({ title: rollback ? "Rollback failed" : "Deploy failed", description: friendlyMessage(e, "the deployment"), tone: "danger" }),
      },
    );
  };

  return (
    <Dialog open={!!state} onOpenChange={(o) => !o && close()}>
      <DialogContent
        size="lg"
        title={isProd ? (rollback ? `Roll production back to v${v}` : "Promote to production") : `Deploy to ${env}`}
        description={
          isProd
            ? `Production serves your end users, Slack and Teams. ${current ? `It is serving v${current} now.` : "Nothing is deployed there yet."}`
            : current
              ? `Currently serving v${current}.`
              : "Nothing is deployed to this environment yet."
        }
        data-testid="promote-dialog"
        footer={
          <>
            <Button onClick={close}>Cancel</Button>
            <Button
              variant={isProd && rollback ? "danger" : "primary"}
              onClick={submit}
              loading={promote.isPending}
              disabled={!ready}
              data-testid="promote-confirm"
            >
              {rollback ? `Roll back ${env} to v${v}` : `Deploy v${v} to ${env}`}
            </Button>
          </>
        }
      >
        <form
          className="flex flex-col gap-4"
          onSubmit={(e) => {
            e.preventDefault();
            submit();
          }}
        >
          <div className="grid gap-4 md:grid-cols-[160px_1fr]">
            <Field label="Version" htmlFor="promote-version">
              <Select id="promote-version" className="font-mono" value={v} onChange={(e) => setVersion(Number(e.target.value))}>
                {versions.map((n) => (
                  <option key={n} value={n}>
                    v{n}
                    {n === current ? " (current)" : ""}
                  </option>
                ))}
              </Select>
            </Field>
            <Field
              label="Release note (required)"
              htmlFor="promote-note"
              hint="What changes for users, and why. Recorded in deployment history and the audit log."
            >
              <Textarea
                id="promote-note"
                data-testid="promote-note"
                rows={2}
                required
                aria-required="true"
                value={note}
                onChange={(e) => setNote(e.target.value)}
                placeholder={rollback ? "Why roll back?" : "Why this change?"}
              />
            </Field>
          </div>
          {current && current !== v ? (
            <div className="flex flex-col gap-1.5">
              <span className="text-xs font-medium text-fg-secondary">
                Changes from v{current} → v{v}
              </span>
              <SpecChanges before={agent.versions[String(current)]} after={agent.versions[String(v)]} beforeLabel={`v${current}`} afterLabel={`v${v}`} />
            </div>
          ) : null}
          {isProd && <UnavailableHelpersNotice spec={agent.versions[String(v)]} />}
          {isProd && (
            <Field
              label={
                <>
                  Type <span className="font-mono font-semibold text-fg">{agentName}</span> or <span className="font-mono font-semibold text-fg">prod</span> to confirm
                </>
              }
              htmlFor="promote-confirm-input"
            >
              <Input
                id="promote-confirm-input"
                data-testid="promote-confirm-input"
                autoComplete="off"
                spellCheck={false}
                className="font-mono"
                value={typed}
                onChange={(e) => setTyped(e.target.value)}
              />
            </Field>
          )}
          {!allowed && <p className="text-xs text-fg-muted">{isProd ? "Only admins can change production." : "Developers and admins can deploy to dev."}</p>}
        </form>
      </DialogContent>
    </Dialog>
  );
};
