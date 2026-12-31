import React, { useState } from "react";
import { Link, useNavigate } from "@tanstack/react-router";
import { GitPullRequest, Kanban, Plus } from "lucide-react";
import type { Work, WorkStatus } from "@yaaf-ai/react";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { WORK_SHOWN, activeSpecOf, useAgents, useStartWork, useWorkList } from "../api/hooks";
import { Button, Dialog, DialogContent, EmptyState, Field, Input, Select, Skeleton, Textarea, useToast } from "../ui";
import { relativeTime, usd } from "../lib/format";
import { friendlyMessage } from "../lib/errors";
import { RoleGate, useAgentNames } from "../components/app/common";
import { RefreshError, tableError } from "../components/app/ErrorState";

const COLUMNS: { title: string; hint: string; statuses: WorkStatus[] }[] = [
  { title: "Needs you", hint: "Nothing waits for you.", statuses: ["needs_you"] },
  { title: "Working", hint: "No agent is working.", statuses: ["working"] },
  { title: "Ready", hint: "Finished work comes here for you to look at.", statuses: ["ready"] },
  { title: "Closed", hint: "What you mark as done comes here.", statuses: ["done", "cancelled"] },
];

const WorkCard: React.FC<{ work: Work; names: Record<string, string> }> = ({ work: w, names }) => {
  const ended = w.tasks.filter((t) => t.status !== "queued" && t.status !== "running").length;
  return (
    <Link
      to="/work/$workId"
      params={{ workId: w.id }}
      className="flex flex-col gap-2 rounded-md border border-line bg-surface p-3 hover:border-line-strong"
      data-testid="work-card"
    >
      <span className="line-clamp-2 text-[13px] font-medium text-fg">{w.title}</span>
      {w.reason && <span className="line-clamp-3 text-xs text-warning">{w.reason}</span>}
      <span className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-fg-muted">
        <span className="truncate">{names[w.agentId] ?? w.agentId}</span>
        {w.tasks.length > 0 && (
          <span>
            {ended} of {w.tasks.length} {w.tasks.length === 1 ? "task" : "tasks"}
          </span>
        )}
        {w.pullRequests.length > 0 && (
          <span className="inline-flex items-center gap-1" title="Pull requests">
            <GitPullRequest className="size-3" aria-label="Pull requests" /> {w.pullRequests.length}
          </span>
        )}
        <span>{usd(w.costUsd)}</span>
        {w.status === "cancelled" && <span>Cancelled</span>}
        <span className="ml-auto">{relativeTime(w.createdAt)}</span>
      </span>
    </Link>
  );
};

const NewWorkDialog: React.FC<{ onClose: () => void }> = ({ onClose }) => {
  const agents = useAgents();
  const start = useStartWork();
  const navigate = useNavigate();
  const toast = useToast();
  const [agentId, setAgentId] = useState("");
  const [prompt, setPrompt] = useState("");
  const [title, setTitle] = useState("");
  const [environment, setEnvironment] = useState("");
  const [cost, setCost] = useState("");
  const lead = agents.data?.find((a) => a.id === (agentId || agents.data[0]?.id));
  const helpers = lead ? (activeSpecOf(lead)?.tools?.builtIn?.delegateAgents ?? []).length : 0;
  const maxCostUsd = Number(cost);
  const ready = !!lead && !!prompt.trim() && maxCostUsd >= 0;
  const submit = () => {
    if (!lead || !ready || start.isPending) return;
    start.mutate(
      { agentId: lead.id, prompt, title: title.trim() || undefined, environment: environment || undefined, limits: maxCostUsd > 0 ? { maxCostUsd } : undefined },
      {
        onSuccess: (w) => void navigate({ to: "/work/$workId", params: { workId: w.id } }),
        onError: (e) => toast({ title: "Couldn't start the work", description: friendlyMessage(e), tone: "danger" }),
      },
    );
  };
  return (
    <Dialog open onOpenChange={(o) => !o && !start.isPending && onClose()}>
      <DialogContent
        title="New piece of work"
        data-testid="new-work-dialog"
        footer={
          <>
            <Button onClick={onClose} disabled={start.isPending}>
              Cancel
            </Button>
            <Button variant="primary" disabled={!ready} loading={start.isPending} onClick={submit} data-testid="start-work-btn">
              Start
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-3">
          <Field
            label="Lead agent"
            htmlFor="work-agent"
            hint={
              helpers > 0
                ? `It can give tasks to itself and to ${helpers} other ${helpers === 1 ? "agent" : "agents"}.`
                : "It can give tasks to itself. To let it use other agents, allow them on its Build tab."
            }
          >
            <Select id="work-agent" value={lead?.id ?? ""} onChange={(e) => setAgentId(e.target.value)}>
              {(agents.data ?? []).map((a) => (
                <option key={a.id} value={a.id}>
                  {activeSpecOf(a)?.metadata.name ?? a.id}
                </option>
              ))}
            </Select>
          </Field>
          <Field label="What should it do?" htmlFor="work-prompt">
            <Textarea id="work-prompt" rows={6} value={prompt} onChange={(e) => setPrompt(e.target.value)} placeholder="Add an export to CSV, Excel and PDF to the orders page." />
          </Field>
          <Field label="Title" htmlFor="work-title" hint="By default the first line of the prompt.">
            <Input id="work-title" maxLength={200} value={title} onChange={(e) => setTitle(e.target.value)} />
          </Field>
          <div className="grid gap-3 md:grid-cols-2">
            <Field label="Version" htmlFor="work-env">
              <Select id="work-env" value={environment} onChange={(e) => setEnvironment(e.target.value)}>
                <option value="">Latest</option>
                <option value="prod">prod</option>
                <option value="dev">dev</option>
              </Select>
            </Field>
            <Field label="Cost limit in USD" htmlFor="work-cost" hint="Empty means none.">
              <Input id="work-cost" type="number" min={0} step="any" value={cost} onChange={(e) => setCost(e.target.value)} />
            </Field>
          </div>
        </div>
      </DialogContent>
    </Dialog>
  );
};

export const WorkPage: React.FC = () => {
  const work = useWorkList();
  const names = useAgentNames();
  const [creating, setCreating] = useState(false);
  const newButton = (
    <RoleGate min="developer">
      <Button variant="primary" size="sm" onClick={() => setCreating(true)} data-testid="new-work-btn">
        <Plus /> New work
      </Button>
    </RoleGate>
  );
  return (
    <Page>
      <PageHeader title="Work" description="Larger jobs that an agent leads. It splits them into tasks and gives those to other agents." actions={newButton} />
      <PageBody wide>
        {work.isLoading ? (
          <Skeleton className="h-64" />
        ) : work.data === undefined ? (
          tableError(work, "the work")
        ) : work.data.length === 0 ? (
          <EmptyState icon={<Kanban />} title="No work yet" description="Start a piece of work here, through the API, or with a trigger on an agent's Deploy tab." />
        ) : (
          <>
            <RefreshError q={work} what="the work" />
            {work.data.filter((w) => w.status !== "done" && w.status !== "cancelled").length >= WORK_SHOWN.open && (
              <p className="pb-3 text-xs text-warning">The board shows the newest {WORK_SHOWN.open} pieces of work that aren't closed. There may be more.</p>
            )}
            <div className="grid gap-4 md:grid-cols-2 xl:grid-cols-4" data-testid="work-board">
              {COLUMNS.map((c) => {
                const cards = work.data.filter((w) => c.statuses.includes(w.status));
                return (
                  <section key={c.title} aria-label={c.title} className="flex min-w-0 flex-col gap-2 rounded-md bg-subtle p-2">
                    <h2 className="flex items-center gap-2 px-1 pt-1 text-xs font-semibold text-fg-secondary">
                      {c.title} <span className="font-normal text-fg-muted">{cards.length}</span>
                    </h2>
                    {cards.map((w) => (
                      <WorkCard key={w.id} work={w} names={names} />
                    ))}
                    {c.title === "Closed" && cards.length >= WORK_SHOWN.closed && <p className="px-1 pb-2 text-xs text-fg-muted">These are the newest {WORK_SHOWN.closed}.</p>}
                    {cards.length === 0 && <p className="px-1 pb-2 text-xs text-fg-muted">{c.hint}</p>}
                  </section>
                );
              })}
            </div>
          </>
        )}
      </PageBody>
      {creating && <NewWorkDialog onClose={() => setCreating(false)} />}
    </Page>
  );
};
