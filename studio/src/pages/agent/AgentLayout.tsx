import React, { useEffect, useState } from "react";
import { Link, Outlet, useBlocker, useParams, useRouterState } from "@tanstack/react-router";
import { Bot, GitMerge, Upload, Undo2 } from "lucide-react";
import type { AgentSpec } from "@yaaf-ai/react";
import { useAgent, usePublishVersion } from "../../api/hooks";
import { useCan } from "../../auth";
import { Page, PageHeader } from "../../shell/PageHeader";
import { Badge, Button, Collapse, Dialog, DialogContent, Field, HarnessBadge, Skeleton, Textarea, cn, useToast } from "../../ui";
import { EnvBadges, RoleGate } from "../../components/app/common";
import { ErrorBanner, ErrorBoundary, ErrorState } from "../../components/app/ErrorState";
import { SpecChanges } from "../../components/app/SpecChanges";
import { friendlyMessage, isNotFound } from "../../lib/errors";
import { AgentWorkspaceProvider, useAgentWorkspace } from "./context";

const TABS = [
  { to: "build", label: "Build" },
  { to: "test", label: "Test" },
  { to: "evals", label: "Evals" },
  { to: "versions", label: "Versions" },
  { to: "deploy", label: "Deploy" },
  { to: "threads", label: "Threads" },
  { to: "runs", label: "Runs" },
  { to: "usage", label: "Usage" },
  { to: "settings", label: "Settings" },
] as const;

/** True when `pathname` is inside this agent's workspace (/agents/<id> or /agents/<id>/...). */
export function isInAgentWorkspace(pathname: string, agentId: string): boolean {
  // Compare the agentId route param exactly: a prefix test would treat /agents/abc2 as
  // part of /agents/abc and let navigation escape the unsaved-draft guard.
  const seg = pathname.split("/");
  let id = seg[2] ?? "";
  try {
    id = decodeURIComponent(id);
  } catch {
    // keep raw
  }
  return seg[1] === "agents" && id === agentId;
}

export const AgentLayout: React.FC = () => {
  const { agentId } = useParams({ from: "/shell/agents/$agentId" });
  const agent = useAgent(agentId);
  const [publishOpen, setPublishOpen] = useState(false);

  // Render data whenever we have it. A failed background refetch shows a banner instead of
  // unmounting the workspace (which would throw away the draft).
  if (agent.data) {
    return (
      <AgentWorkspaceProvider key={agent.data.id} agent={agent.data} openPublish={() => setPublishOpen(true)}>
        <AgentFrame
          publishOpen={publishOpen}
          setPublishOpen={setPublishOpen}
          refreshError={agent.isError ? agent.error : null}
          onRetry={() => void agent.refetch()}
        />
      </AgentWorkspaceProvider>
    );
  }
  if (agent.isError) {
    return (
      <div className="flex h-full items-center justify-center">
        {isNotFound(agent.error) ? (
          <ErrorState
            error={agent.error}
            what="this agent"
            action={
              <Button asChild variant="primary">
                <Link to="/agents">Back to agents</Link>
              </Button>
            }
          />
        ) : (
          <ErrorState error={agent.error} what="this agent" onRetry={() => void agent.refetch()} retrying={agent.isFetching} />
        )}
      </div>
    );
  }
  return (
    <Page>
      <div className="flex flex-col gap-3 border-b border-line bg-surface px-6 py-5" aria-busy>
        <Skeleton className="h-3 w-32" />
        <Skeleton className="h-6 w-64" />
        <Skeleton className="h-4 w-96" />
      </div>
    </Page>
  );
};

const AgentFrame: React.FC<{
  publishOpen: boolean;
  setPublishOpen: (o: boolean) => void;
  refreshError: unknown;
  onRetry: () => void;
}> = ({ publishOpen, setPublishOpen, refreshError, onRetry }) => {
  const ws = useAgentWorkspace();
  const { agent, draft, dirty } = ws;
  const can = useCan();
  const pathname = useRouterState({ select: (s) => s.location.pathname });
  const toast = useToast();

  // Cmd/Ctrl+S opens the publish dialog anywhere in the agent workspace.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "s") {
        e.preventDefault();
        if (dirty && can("developer")) setPublishOpen(true);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [dirty, can, setPublishOpen]);

  const blocker = useBlocker({
    shouldBlockFn: ({ next }) => dirty && !isInAgentWorkspace(next.pathname, agent.id),
    enableBeforeUnload: () => dirty,
    withResolver: true,
  });

  const discard = () => {
    const previous: AgentSpec = draft;
    ws.discard();
    toast({ title: "Draft discarded", tone: "neutral", action: { label: "Undo", onClick: () => ws.setDraft(previous) } });
  };

  return (
    <Page>
      <PageHeader
        crumbs={[{ label: "Agents", to: "/agents" }, { label: draft.metadata?.name || agent.id }]}
        title={ws.published.metadata?.name || agent.id}
        meta={
          <>
            <Badge className="font-mono" data-testid="agent-version-badge">
              v{agent.latestVersion}
            </Badge>
            {ws.published.runtime?.harness && <HarnessBadge harness={ws.published.runtime.harness} />}
            <EnvBadges agent={agent} className="hidden md:inline-flex" />
            {agent.archived && <Badge>Archived</Badge>}
            {dirty && (
              <Badge tone="warning" dot className="animate-fade-in" data-testid="draft-indicator">
                Unsaved draft
              </Badge>
            )}
          </>
        }
        description={ws.published.metadata?.description}
        actions={
          <>
            {dirty && (
              <Button variant="ghost" className="animate-fade-in" onClick={discard} data-testid="discard-draft-btn">
                <Undo2 /> Discard
              </Button>
            )}
            <RoleGate min="developer">
              <Button variant="primary" disabled={!dirty} onClick={() => setPublishOpen(true)} data-testid="save-version-btn">
                <Upload /> Publish v{agent.latestVersion + 1}
              </Button>
            </RoleGate>
          </>
        }
      >
        <nav aria-label="Agent sections" className="-mb-px mt-3 flex gap-1 overflow-x-auto">
          {TABS.map((t) => {
            const href = `/agents/${agent.id}/${t.to}`;
            const active = pathname === href || pathname.startsWith(`${href}/`);
            return (
              <Link
                key={t.to}
                to={`/agents/$agentId/${t.to}`}
                params={{ agentId: agent.id }}
                data-testid={`agent-tab-${t.to}`}
                aria-current={active ? "page" : undefined}
                className={cn(
                  "whitespace-nowrap border-b-2 px-3 pb-2.5 pt-1 text-[13px] font-medium transition-colors",
                  active ? "border-accent text-fg" : "border-transparent text-fg-muted hover:text-fg",
                )}
              >
                {t.label}
              </Link>
            );
          })}
        </nav>
      </PageHeader>

      <Collapse open={Boolean(refreshError || ws.newerVersion)}>
        <div className="flex shrink-0 flex-col gap-2 border-b border-line bg-canvas px-6 py-2">
          {refreshError ? <ErrorBanner error={refreshError} what="this agent" onRetry={onRetry} /> : null}
          {ws.newerVersion && <NewerVersionBanner version={ws.newerVersion} baseVersion={ws.baseVersion} />}
        </div>
      </Collapse>

      <div className="min-h-0 flex-1 overflow-hidden">
        <ErrorBoundary area="this tab" resetKey={pathname}>
          {/* Keyed by tab, not by path, so opening a version inside Versions doesn't remount the tab. */}
          <div key={pathname.split("/")[3]} className="h-full animate-fade-in">
            <Outlet />
          </div>
        </ErrorBoundary>
      </div>

      <Collapse open={dirty}>
        <div
          role="region"
          aria-label="Unsaved changes"
          data-testid="draft-bar"
          className="flex shrink-0 items-center justify-between gap-3 border-t border-line bg-surface px-6 py-2 text-[13px] shadow-[0_-1px_3px_rgba(0,0,0,0.04)]"
        >
          <span className="flex min-w-0 items-center gap-2 text-fg-secondary">
            <span aria-hidden className="size-2 shrink-0 rounded-full bg-warning" />
            <span className="truncate">
              Unsaved changes
              <span className="text-fg-muted"> · based on v{ws.baseVersion}</span>
            </span>
          </span>
          <span className="flex items-center gap-2">
            <Button size="sm" variant="ghost" onClick={discard} data-testid="draft-bar-discard">
              Discard
            </Button>
            <RoleGate min="developer">
              <Button size="sm" variant="primary" onClick={() => setPublishOpen(true)} data-testid="draft-bar-publish">
                <Upload /> Publish
              </Button>
            </RoleGate>
          </span>
        </div>
      </Collapse>

      <PublishDialog open={publishOpen} onOpenChange={setPublishOpen} />

      <Dialog open={blocker.status === "blocked"} onOpenChange={(o) => !o && blocker.reset?.()}>
        <DialogContent
          size="sm"
          title="Discard unsaved changes?"
          description="Your draft hasn't been published. Leaving now discards it."
          footer={
            <>
              <Button onClick={() => blocker.reset?.()}>Keep editing</Button>
              <Button variant="danger" onClick={() => blocker.proceed?.()} data-testid="discard-and-leave">
                Discard and leave
              </Button>
            </>
          }
        >
          {null}
        </DialogContent>
      </Dialog>
    </Page>
  );
};

/**
 * Someone published while this draft had unsaved edits: keep the draft, let the user decide.
 * The versions are props because the workspace forgets them while the banner is still closing.
 */
const NewerVersionBanner: React.FC<{ version: number; baseVersion: number }> = ({ version: v, baseVersion }) => {
  const ws = useAgentWorkspace();
  const author = ws.agent.versionMeta?.[String(v)]?.author;
  return (
    <div
      role="alert"
      data-testid="newer-version-banner"
      className="flex flex-wrap items-center gap-x-3 gap-y-2 rounded-sm border border-info/40 bg-info-subtle px-3 py-2 text-[13px] text-fg"
    >
      <GitMerge className="size-4 shrink-0 text-info" aria-hidden />
      <span className="min-w-0 flex-1">
        <span className="font-medium">
          v{v} was published{author ? ` by ${author}` : ""} while you were editing.
        </span>{" "}
        <span className="text-fg-secondary">Your draft is based on v{baseVersion} and has been kept.</span>
      </span>
      <span className="flex items-center gap-2">
        <Button size="sm" onClick={ws.loadLatest} data-testid="load-newer-version">
          Discard my changes and load v{v}
        </Button>
        <Button size="sm" variant="primary" onClick={ws.keepEditing} data-testid="keep-editing">
          Keep editing
        </Button>
      </span>
    </div>
  );
};

const PublishDialog: React.FC<{ open: boolean; onOpenChange: (o: boolean) => void }> = ({ open, onOpenChange }) => {
  const ws = useAgentWorkspace();
  const publish = usePublishVersion(ws.agent.id);
  const toast = useToast();
  const [note, setNote] = useState("");
  const latest = ws.agent.latestVersion;
  const next = latest + 1;

  const submit = (e: React.FormEvent) => {
    e.preventDefault();
    if (publish.isPending) return;
    publish.mutate(
      // The server assigns the version; publishing always lands on top of the latest one.
      { spec: { ...ws.draft, metadata: { ...ws.draft.metadata, version: ws.published.metadata?.version } }, note },
      {
        onSuccess: (rec) => {
          ws.acceptPublished(rec);
          toast({ title: `Published v${rec.latestVersion}`, description: note || undefined, tone: "success" });
          setNote("");
          onOpenChange(false);
        },
        onError: (err) => toast({ title: "Publish failed", description: friendlyMessage(err, "this agent"), tone: "danger" }),
      },
    );
  };

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        size="lg"
        title={`Publish v${next}`}
        description="Versions are immutable. Publishing also updates dev; prod changes only when you promote."
        data-testid="publish-dialog"
        footer={
          <>
            <Button onClick={() => onOpenChange(false)}>Cancel</Button>
            <Button variant="primary" type="submit" form="publish-form" loading={publish.isPending} data-testid="publish-confirm">
              Publish v{next}
            </Button>
          </>
        }
      >
        <form id="publish-form" onSubmit={submit} className="flex flex-col gap-4">
          {ws.newerVersion && (
            <p className="rounded-sm border border-info/40 bg-info-subtle px-3 py-2 text-[13px] text-fg" data-testid="publish-rebase-note">
              Your draft started from v{ws.baseVersion}, but v{latest} is now the latest. Publishing creates v{next} from your draft, so
              changes made in v{latest} that aren't in your draft will be replaced. Review the changes below.
            </p>
          )}
          <Field label="Release note" htmlFor="publish-note" hint="Optional. Shown in version history and the audit log.">
            <Textarea
              id="publish-note"
              data-testid="publish-note"
              autoFocus
              rows={2}
              placeholder="e.g. Switch to OpenAI Agents SDK for lower latency"
              value={note}
              onChange={(e) => setNote(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) submit(e);
              }}
            />
          </Field>
          <div className="flex flex-col gap-1.5">
            <span className="text-xs font-medium text-fg-secondary">Changes from v{latest}</span>
            <SpecChanges before={ws.published} after={ws.draft} beforeLabel={`v${latest}`} afterLabel="draft" />
          </div>
        </form>
      </DialogContent>
    </Dialog>
  );
};
