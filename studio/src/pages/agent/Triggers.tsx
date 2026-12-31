import React, { useRef, useState } from "react";
import { FlaskConical, KeyRound, Pencil, Plus, Trash2, Zap } from "lucide-react";
import type { AgentTrigger, AgentTriggerInput, TriggerCondition, WorkTrigger } from "@yaaf-ai/react";
import { useDeleteTrigger, useGitAccess, useRenewTriggerSecret, useSaveTrigger, useTestTrigger, useTriggers } from "../../api/hooks";
import { API_BASE } from "../../api/client";
import { useCan } from "../../auth";
import { RoleGate } from "../../components/app/common";
import { friendlyMessage } from "../../lib/errors";
import { relativeTime } from "../../lib/format";
import { Badge, Button, Card, CopyButton, Dialog, DialogContent, EmptyState, EnvBadge, Field, Input, Select, Switch, SwitchRow, Textarea, useToast } from "../../ui";

const addressOf = (t: AgentTrigger) => t.url || new URL(t.path ?? "", API_BASE).href;

const words = (text: string) => text.split(/[\s,]+/).filter(Boolean);

const inputOf = (t: AgentTrigger): AgentTriggerInput => ({
  agentId: t.agentId,
  name: t.name,
  prompt: t.prompt,
  source: t.source,
  github: t.github,
  work: t.work,
  environment: t.environment,
  conditions: t.conditions,
  endUserId: t.endUserId,
  accountId: t.accountId,
  runsPerDay: t.runsPerDay,
  enabled: t.enabled,
});

const showConditions = (cs?: TriggerCondition[]) => (cs ?? []).map((c) => `${c.field} = ${c.values.map((v) => (v.includes(",") ? `"${v}"` : v)).join(", ")}`).join("\n");

/** Reads one condition per line, such as `issue.state = open, "needs triage, urgent"`. */
function readConditions(text: string): TriggerCondition[] | string {
  const out: TriggerCondition[] = [];
  for (const line of text.split("\n").map((l) => l.trim())) {
    if (!line) continue;
    const at = line.indexOf("=");
    const values = (line.slice(at + 1).match(/\s*"[^"]*"\s*(?=,|$)|[^,]+/g) ?? []).map((v) => v.trim().replace(/^"(.*,.*)"$/, "$1")).filter(Boolean);
    if (at < 1 || values.length === 0) return `Write “${line}” as field = value.`;
    out.push({ field: line.slice(0, at).trim(), values });
  }
  return out;
}

const deliveryText: Record<string, string> = {
  started: "started the agent",
  duplicate: "came before, so it started nothing",
  ignored: "was ignored",
  refused: "was refused",
};

type Draft = {
  name: string;
  prompt: string;
  conditions: string;
  environment: string;
  runsPerDay: string;
  source: "webhook" | "github";
  gitAccessId: string;
  events: string;
  repositories: string;
  checkout: boolean;
  bots: boolean;
  work: boolean;
  about: string;
  title: string;
  /** What the dialog doesn't show. */
  limits?: WorkTrigger["limits"];
};
const emptyDraft: Draft = {
  name: "",
  prompt: "",
  conditions: "",
  environment: "prod",
  runsPerDay: "200",
  source: "webhook",
  gitAccessId: "",
  events: "",
  repositories: "",
  checkout: true,
  bots: false,
  work: false,
  about: "",
  title: "",
};

export const TriggersSection: React.FC<{ agentId: string; inProd: boolean }> = ({ agentId, inProd }) => {
  const triggers = useTriggers(agentId);
  const apps = (useGitAccess().data ?? []).filter((a) => a.kind === "github_app");
  const save = useSaveTrigger();
  const renew = useRenewTriggerSecret();
  const del = useDeleteTrigger();
  const toast = useToast();
  const can = useCan();
  const [editing, setEditing] = useState<AgentTrigger | "new" | null>(null);
  const [draft, setDraft] = useState<Draft>(emptyDraft);
  const [fresh, setFresh] = useState<AgentTrigger | null>(null); // with its secret
  const [renewing, setRenewing] = useState<AgentTrigger | null>(null);
  const [deleting, setDeleting] = useState<AgentTrigger | null>(null);
  const [testing, setTesting] = useState<AgentTrigger | null>(null);

  const conditions = readConditions(draft.conditions);
  const runsPerDay = Number(draft.runsPerDay);
  const github = draft.source === "github";
  const ready = (!github || (!!draft.gitAccessId && words(draft.events).length > 0)) && !!draft.name.trim() && !!draft.prompt.trim() && Array.isArray(conditions) && Number.isInteger(runsPerDay) && runsPerDay > 0;
  const set = (change: Partial<Draft>) => setDraft((d) => ({ ...d, ...change }));
  const failed = (title: string) => (e: unknown) => toast({ title, description: friendlyMessage(e), tone: "danger" });

  const openNew = () => {
    setDraft(emptyDraft);
    setEditing("new");
  };
  const openEdit = (t: AgentTrigger) => {
    setDraft({
      name: t.name,
      prompt: t.prompt,
      conditions: showConditions(t.conditions),
      environment: t.environment,
      runsPerDay: String(t.runsPerDay),
      source: t.source,
      gitAccessId: t.github?.gitAccessId ?? "",
      events: (t.github?.events ?? []).join(", "),
      repositories: (t.github?.repositories ?? []).join(", "),
      checkout: t.github?.checkout ?? false,
      bots: t.github?.bots ?? false,
      work: !!t.work,
      about: t.work?.about ?? "",
      title: t.work?.title ?? "",
      limits: t.work?.limits,
    });
    setEditing(t);
  };
  const submit = () => {
    if (!editing || !Array.isArray(conditions) || save.isPending) return;
    const old = editing === "new" ? undefined : editing;
    save.mutate(
      {
        ...(old ? inputOf(old) : { agentId }),
        id: old?.id,
        name: draft.name.trim(),
        prompt: draft.prompt,
        environment: draft.environment,
        runsPerDay,
        // As they were, if nobody changed them: the text can't show every value.
        conditions: old && draft.conditions === showConditions(old.conditions) ? old.conditions : conditions,
        source: draft.source,
        github: github
          ? { gitAccessId: draft.gitAccessId, events: words(draft.events), repositories: words(draft.repositories), checkout: draft.checkout, bots: draft.bots }
          : undefined,
        work: draft.work ? { about: draft.about.trim(), title: draft.title.trim(), limits: draft.limits } : undefined,
      },
      {
        onSuccess: (t) => {
          setEditing(null);
          if (t.secret) setFresh(t);
          else toast({ title: "Trigger saved", tone: "success" });
        },
        onError: failed("Couldn't save the trigger"),
      },
    );
  };

  return (
    <section className="flex flex-col gap-4" data-testid="triggers-section">
      <div className="flex items-center justify-between gap-3">
        <div>
          <h2 className="text-sm font-semibold text-fg">Triggers</h2>
          <p className="text-xs text-fg-muted">Start this agent when something happens on GitHub, or when another service sends a signed event.</p>
        </div>
        <RoleGate min="developer">
          <Button size="sm" onClick={openNew} data-testid="new-trigger-btn">
            <Plus /> New trigger
          </Button>
        </RoleGate>
      </div>

      <Card>
        <div className="divide-y divide-line-subtle">
          {triggers.isError ? (
            <EmptyState icon={<Zap />} title="Couldn't load the triggers" description={friendlyMessage(triggers.error)} className="py-8" />
          ) : (triggers.data ?? []).length === 0 ? (
            <EmptyState
              icon={<Zap />}
              title={triggers.isPending ? "Loading triggers" : "No triggers yet"}
              description={triggers.isPending ? undefined : "Add one for a GitHub App that the workspace uses, or for any service that can sign its events."}
              className="py-8"
            />
          ) : (
            (triggers.data ?? []).map((t) => (
              <div key={t.id} className="flex flex-wrap items-center justify-between gap-3 px-4 py-3" data-testid={`trigger-row-${t.id}`}>
                <div className="min-w-0 flex-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="text-[13px] font-medium text-fg">{t.name}</span>
                    <EnvBadge env={t.environment} />
                    {!t.enabled && <Badge>Paused</Badge>}
                    {t.work && <Badge title="Its events start pieces of work.">Work</Badge>}
                    {t.environment === "prod" && !inProd && (
                      <Badge tone="warning" title="Its runs fail until a version of this agent is in prod.">
                        Nothing in prod to run
                      </Badge>
                    )}
                  </div>
                  <p className="mt-0.5 truncate text-xs text-fg-secondary">{t.prompt}</p>
                  <p className="mt-0.5 flex min-w-0 items-center gap-1 text-[11px] text-fg-muted">
                    {t.github ? (
                      <span className="truncate font-mono">GitHub: {t.github.events.join(", ")}</span>
                    ) : (
                      <>
                        <span className="truncate font-mono">{addressOf(t)}</span>
                        <CopyButton value={addressOf(t)} label={`Copy the address of ${t.name}`} />
                      </>
                    )}
                  </p>
                  <p className="mt-0.5 text-[11px] text-fg-muted" data-testid={`trigger-delivery-${t.id}`}>
                    {t.lastDelivery
                      ? `The last event, ${relativeTime(t.lastDelivery.at)}, ${deliveryText[t.lastDelivery.status] ?? t.lastDelivery.status}${t.lastDelivery.reason ? `: ${t.lastDelivery.reason}` : ""}.`
                      : "No events yet."}
                  </p>
                </div>
                <div className="flex items-center gap-1">
                  <Switch
                    className="mr-1"
                    aria-label={`Toggle trigger ${t.name}`}
                    checked={t.enabled}
                    disabled={!can("developer") || save.isPending}
                    onCheckedChange={(enabled) => save.mutate({ ...inputOf(t), id: t.id, enabled }, { onError: failed("Update failed") })}
                  />
                  <Button size="sm" variant="ghost" title="Try an event" aria-label={`Try an event on ${t.name}`} onClick={() => setTesting(t)}>
                    <FlaskConical className="size-3.5" />
                  </Button>
                  {can("developer") && (
                    <>
                      <Button size="sm" variant="ghost" title="Edit" aria-label={`Edit trigger ${t.name}`} onClick={() => openEdit(t)}>
                        <Pencil className="size-3.5" />
                      </Button>
                      {!t.github && (
                        <Button size="sm" variant="ghost" title="New secret" aria-label={`New secret for ${t.name}`} onClick={() => setRenewing(t)}>
                          <KeyRound className="size-3.5" />
                        </Button>
                      )}
                      <Button size="sm" variant="ghost" title="Delete" aria-label={`Delete trigger ${t.name}`} onClick={() => setDeleting(t)}>
                        <Trash2 className="size-3.5" />
                      </Button>
                    </>
                  )}
                </div>
              </div>
            ))
          )}
        </div>
      </Card>

      {/* The secret is only in the answer: closing before it comes would lose it. */}
      <Dialog open={!!editing} onOpenChange={(o) => !o && !save.isPending && setEditing(null)}>
        <DialogContent
          title={editing === "new" ? "New trigger" : "Edit trigger"}
          data-testid="trigger-dialog"
          footer={
            <>
              <Button onClick={() => setEditing(null)} disabled={save.isPending}>
                Cancel
              </Button>
              <Button variant="primary" disabled={!ready} loading={save.isPending} onClick={submit} data-testid="save-trigger-btn">
                {editing === "new" ? "Create trigger" : "Save"}
              </Button>
            </>
          }
        >
          <div className="flex flex-col gap-3">
            <Field label="Name" htmlFor="trigger-name">
              <Input id="trigger-name" value={draft.name} onChange={(e) => set({ name: e.target.value })} placeholder={github ? "Issues for the agent" : "New support tickets"} />
            </Field>
            {editing === "new" && apps.length > 0 && (
              <Field label="Events from" htmlFor="trigger-source">
                <Select
                  id="trigger-source"
                  value={draft.source}
                  onChange={(e) => set({ source: e.target.value as Draft["source"], gitAccessId: draft.gitAccessId || apps[0].id })}
                >
                  <option value="webhook">Another service, by webhook</option>
                  <option value="github">GitHub</option>
                </Select>
              </Field>
            )}
            {github && (
              <>
                {(apps.length > 1 || !apps.some((a) => a.id === draft.gitAccessId)) && (
                  <Field label="Git access" htmlFor="trigger-git" hint="The GitHub App whose events count.">
                    <Select id="trigger-git" value={draft.gitAccessId} onChange={(e) => set({ gitAccessId: e.target.value })}>
                      {!apps.some((a) => a.id === draft.gitAccessId) && <option value={draft.gitAccessId}>Deleted</option>}
                      {apps.map((a) => (
                        <option key={a.id} value={a.id}>
                          {a.repositories.join(", ")}
                        </option>
                      ))}
                    </Select>
                  </Field>
                )}
                <div className="grid gap-3 md:grid-cols-2">
                  <Field label="Events" htmlFor="trigger-events" hint="Separated by commas. Tick them in the app's settings on GitHub too.">
                    <Input id="trigger-events" className="font-mono text-xs" value={draft.events} onChange={(e) => set({ events: e.target.value })} placeholder="issues.labeled" />
                  </Field>
                  <Field label="Only in these repositories" htmlFor="trigger-repositories" hint="Empty means all of the app's.">
                    <Input
                      id="trigger-repositories"
                      className="font-mono text-xs"
                      value={draft.repositories}
                      onChange={(e) => set({ repositories: e.target.value })}
                      placeholder="github.com/acme/shop"
                    />
                  </Field>
                </div>
              </>
            )}
            <Field
              label="Prompt"
              htmlFor="trigger-prompt"
              hint={
                <>
                  <span className="font-mono">{github ? "{{issue.title}}" : "{{ticket.subject}}"}</span> stands for a field of the event, and <span className="font-mono">{"{{.}}"}</span> for all of it.
                </>
              }
            >
              <Textarea
                id="trigger-prompt"
                rows={4}
                value={draft.prompt}
                onChange={(e) => set({ prompt: e.target.value })}
                placeholder={github ? "Work on issue {{issue.number}}: {{issue.title}}\n\n{{issue.body}}" : "Answer ticket {{ticket.id}}.\n\n{{ticket.description}}"}
              />
            </Field>
            <Field
              label="Only when"
              htmlFor="trigger-conditions"
              error={typeof conditions === "string" ? conditions : undefined}
              hint="One condition per line, all of which the event must meet. Leave this empty to start on each event."
            >
              <Textarea
                id="trigger-conditions"
                rows={2}
                className="font-mono text-xs"
                value={draft.conditions}
                onChange={(e) => set({ conditions: e.target.value })}
                placeholder={github ? "label.name = agent" : "ticket.priority = high, urgent"}
              />
            </Field>
            {github && (
              <>
                <SwitchRow
                  id="trigger-checkout"
                  label="Work in the event's repository"
                  description="The agent gets this repository in place of its own ones."
                  checked={draft.checkout}
                  onCheckedChange={(checkout) => set({ checkout })}
                />
                <SwitchRow
                  id="trigger-bots"
                  label="Let other apps start it"
                  description="Events that the app itself caused never start the agent."
                  checked={draft.bots}
                  onCheckedChange={(bots) => set({ bots })}
                />
              </>
            )}
            <SwitchRow
              id="trigger-work"
              label="Start a piece of work"
              description={
                github
                  ? "The agent can split it into tasks for other agents. Later events on the same issue or pull request go to the same piece of work."
                  : "The agent can split it into tasks for other agents."
              }
              checked={draft.work}
              onCheckedChange={(work) => set({ work })}
            />
            {draft.work && !github && (
              <div className="grid gap-3 md:grid-cols-2">
                <Field label="Field that tells work apart" htmlFor="trigger-about" hint="Later events with the same value go to the same piece of work.">
                  <Input id="trigger-about" className="font-mono text-xs" value={draft.about} onChange={(e) => set({ about: e.target.value })} placeholder="ticket.id" />
                </Field>
                <Field label="Field with the title" htmlFor="trigger-title">
                  <Input id="trigger-title" className="font-mono text-xs" value={draft.title} onChange={(e) => set({ title: e.target.value })} placeholder="ticket.subject" />
                </Field>
              </div>
            )}
            <div className="grid gap-3 md:grid-cols-2">
              <Field
                label="Environment"
                htmlFor="trigger-env"
                hint={draft.environment === "prod" && !inProd ? "This agent isn't in prod yet. Runs fail until a version is promoted." : undefined}
              >
                <Select id="trigger-env" value={draft.environment} onChange={(e) => set({ environment: e.target.value })}>
                  <option value="prod">prod</option>
                  <option value="dev">dev</option>
                </Select>
              </Field>
              <Field label="Runs per day at most" htmlFor="trigger-limit">
                <Input id="trigger-limit" type="number" min={1} max={100000} value={draft.runsPerDay} onChange={(e) => set({ runsPerDay: e.target.value })} />
              </Field>
            </div>
          </div>
        </DialogContent>
      </Dialog>

      <Dialog open={!!fresh} onOpenChange={(o) => !o && setFresh(null)}>
        <DialogContent
          title="Copy your signing secret"
          description="This is the only time the secret is shown. Give it and the address to the service that sends the events."
          data-testid="trigger-secret-dialog"
          footer={
            <Button variant="primary" onClick={() => setFresh(null)}>
              Done
            </Button>
          }
        >
          {fresh && (
            <div className="flex flex-col gap-3">
              <Field label="Address" htmlFor="trigger-url">
                <div className="flex items-center gap-2">
                  <Input id="trigger-url" readOnly value={addressOf(fresh)} className="font-mono text-xs" onFocus={(e) => e.target.select()} />
                  <CopyButton value={addressOf(fresh)} label="Copy address" />
                </div>
              </Field>
              <Field label="Secret" htmlFor="trigger-secret">
                <div className="flex items-center gap-2">
                  <Input id="trigger-secret" readOnly value={fresh.secret} className="font-mono text-xs" onFocus={(e) => e.target.select()} />
                  <CopyButton value={fresh.secret ?? ""} label="Copy secret" />
                </div>
              </Field>
            </div>
          )}
        </DialogContent>
      </Dialog>

      <Dialog open={!!renewing} onOpenChange={(o) => !o && !renew.isPending && setRenewing(null)}>
        <DialogContent
          size="sm"
          title="Make a new secret?"
          description={`Events for ${renewing?.name ?? ""} that are signed with the old secret are refused at once.`}
          footer={
            <>
              <Button onClick={() => setRenewing(null)} disabled={renew.isPending}>
                Cancel
              </Button>
              <Button
                variant="primary"
                loading={renew.isPending}
                onClick={() =>
                  renewing &&
                  renew.mutate(renewing.id, {
                    onSuccess: (t) => {
                      setRenewing(null);
                      setFresh(t);
                    },
                    onError: failed("Couldn't make a new secret"),
                  })
                }
              >
                Make a new secret
              </Button>
            </>
          }
        />
      </Dialog>

      <Dialog open={!!deleting} onOpenChange={(o) => !o && setDeleting(null)}>
        <DialogContent
          size="sm"
          title="Delete trigger?"
          description={`Events sent to ${deleting?.name ?? ""} no longer start this agent, and its secret is deleted.`}
          footer={
            <>
              <Button onClick={() => setDeleting(null)}>Cancel</Button>
              <Button
                variant="danger"
                loading={del.isPending}
                onClick={() =>
                  deleting &&
                  del.mutate(deleting.id, {
                    onSuccess: () => {
                      toast({ title: "Trigger deleted", tone: "success" });
                      setDeleting(null);
                    },
                    onError: failed("Couldn't delete"),
                  })
                }
              >
                Delete
              </Button>
            </>
          }
        />
      </Dialog>

      {testing && <TestDialog key={testing.id} trigger={testing} onClose={() => setTesting(null)} />}
    </section>
  );
};

const TestDialog: React.FC<{ trigger: AgentTrigger; onClose: () => void }> = ({ trigger, onClose }) => {
  const test = useTestTrigger();
  const [text, setText] = useState("");
  const [error, setError] = useState("");
  const shown = useRef("");

  const run = () => {
    let event: unknown;
    try {
      event = JSON.parse(text);
    } catch {
      setError("This isn't valid JSON.");
      return;
    }
    shown.current = text;
    test.mutate({ id: trigger.id, event }, { onError: (e) => setError(friendlyMessage(e)) });
  };
  const result = text === shown.current ? test.data : undefined;

  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent
        title={`Try an event on ${trigger.name}`}
        description="See what an event would tell the agent. Nothing starts."
        data-testid="trigger-test-dialog"
        footer={
          <>
            <Button onClick={onClose}>Close</Button>
            <Button variant="primary" disabled={!text.trim()} loading={test.isPending} onClick={run}>
              Try it
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-3">
          <Field label="Event" htmlFor="trigger-event" error={error || undefined}>
            <Textarea
              id="trigger-event"
              rows={6}
              className="font-mono text-xs"
              value={text}
              onChange={(e) => {
                setText(e.target.value);
                setError("");
              }}
              placeholder={'{ "ticket": { "id": 7 } }'}
            />
          </Field>
          {result && (
            <div className="flex flex-col gap-1 text-xs" data-testid="trigger-test-result" role="status">
              <span className="text-fg">{result.starts ? "The agent would start with this prompt:" : `This event would be ignored: ${result.reason}.`}</span>
              {result.prompt && <pre className="max-h-60 overflow-auto rounded-md bg-subtle p-3 whitespace-pre-wrap text-fg-secondary">{result.prompt}</pre>}
            </div>
          )}
        </div>
      </DialogContent>
    </Dialog>
  );
};
