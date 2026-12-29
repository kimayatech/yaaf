import React, { useState } from "react";
import { useSearch } from "@tanstack/react-router";
import { useMutation, useQuery } from "@tanstack/react-query";
import { AlertTriangle, Loader2 } from "lucide-react";
import { YaafApiError, type AppConnectionRequest, type AppPermission } from "@yaaf-ai/react";
import { client } from "../api/client";
import { Button, Checkbox, Field, Select } from "../ui";
import { friendlyMessage } from "../lib/errors";
import { ROLE_LABEL } from "../auth";

const Frame: React.FC<{ children: React.ReactNode }> = ({ children }) => (
  <div className="flex min-h-full items-center justify-center bg-canvas px-4 py-12">
    <div className="w-full max-w-md">
      <div className="mb-6 flex items-center gap-2.5">
        <span className="flex size-9 items-center justify-center rounded-sm bg-accent font-mono text-base font-semibold text-on-accent">y</span>
        <span className="text-lg font-semibold tracking-tight text-fg">yaaf Studio</span>
      </div>
      <div className="rounded-md border border-line bg-surface p-6 shadow-sm">{children}</div>
    </div>
  </div>
);

/** The control plane's own words when it refused the request: they say what to do next. */
function reason(err: unknown): string {
  const said = err instanceof YaafApiError && err.status < 500 ? (err.body as { error?: string } | undefined)?.error : undefined;
  return said ? said.charAt(0).toUpperCase() + said.slice(1) + "." : friendlyMessage(err);
}

/** Where an AI app sends people to let it use yaaf. The control plane has checked the request. */
export const ConnectAppPage: React.FC = () => {
  const { request = "" } = useSearch({ strict: false }) as { request?: string };
  const q = useQuery({ queryKey: ["connect-app", request], queryFn: () => client.getAppConnectionRequest(request), retry: false, refetchOnWindowFocus: false });
  if (q.isPending) {
    return (
      <div className="flex h-full items-center justify-center bg-canvas text-fg-muted" role="status">
        <Loader2 className="size-5 animate-spin" aria-hidden />
        <span className="sr-only">Loading…</span>
      </div>
    );
  }
  if (q.isError) {
    return (
      <Frame>
        <h1 className="text-lg font-semibold text-fg">Can't connect this app</h1>
        <p role="alert" className="mt-2 text-[13px] text-fg-secondary" data-testid="connect-app-error">
          {reason(q.error)}
        </p>
      </Frame>
    );
  }
  return <Consent request={request} app={q.data} />;
};

const Consent: React.FC<{ request: string; app: AppConnectionRequest }> = ({ request, app }) => {
  const current = client.selectedWorkspace();
  const [workspaceId, setWorkspaceId] = useState(app.workspaces.find((w) => w.id === current)?.id ?? app.workspaces[0]?.id ?? "");
  const asksBuild = app.permissions.includes("build");
  const [build, setBuild] = useState(asksBuild);
  // Off until the person turns it on: it reaches the agents' users, not only the workspace.
  const asksPublish = app.permissions.includes("publish");
  const [publish, setPublish] = useState(false);
  const role = app.workspaces.find((w) => w.id === workspaceId)?.role;
  const isAdmin = role === "admin";
  const answer = useMutation({
    mutationFn: (approve: boolean) => {
      const permissions: AppPermission[] = ["read"];
      if (build) permissions.push("build");
      if (publish && isAdmin) permissions.push("publish");
      return client.answerAppConnectionRequest(request, approve ? { approve, workspaceId, permissions } : { approve });
    },
    onSuccess: (r) => window.location.assign(r.redirectTo),
  });
  // Stay busy after a success too: the browser is on its way to the app.
  const busy = answer.isPending || answer.isSuccess;

  return (
    <Frame>
      <h1 className="text-lg font-semibold text-fg">Connect {app.name} to yaaf?</h1>
      <p className="mt-1 text-[13px] text-fg-secondary">
        You're signed in as <span className="font-medium text-fg">{app.email}</span>. The app will act as you in one workspace.
      </p>
      <dl className="mt-4 grid grid-cols-[auto_1fr] gap-x-4 gap-y-1.5 rounded-sm border border-line-subtle bg-subtle px-3 py-2.5 text-[13px]">
        <dt className="text-fg-muted">App from</dt>
        <dd className="break-all font-mono text-xs leading-5 text-fg" data-testid="connect-app-host">
          {app.clientHost}
        </dd>
        <dt className="text-fg-muted">Sends you to</dt>
        <dd className="break-all font-mono text-xs leading-5 text-fg" data-testid="connect-app-redirect">
          {app.redirectHost}
        </dd>
      </dl>
      {app.local && (
        <div role="note" className="mt-3 flex gap-2 rounded-sm border border-warning/30 bg-warning-subtle px-3 py-2 text-[13px] text-fg" data-testid="connect-app-local">
          <AlertTriangle className="mt-0.5 size-4 shrink-0 text-warning" aria-hidden />
          <span>This app runs on your computer, and yaaf can't check which program is asking. Continue only if you just started this yourself.</span>
        </div>
      )}

      {app.workspaces.length === 0 ? (
        <p role="alert" className="mt-4 text-[13px] text-danger">
          You don't have access to a workspace that this app can use.
        </p>
      ) : (
        <div className="mt-5 flex flex-col gap-5">
          <Field label="Workspace" htmlFor="connect-workspace">
            <Select id="connect-workspace" value={workspaceId} onChange={(e) => setWorkspaceId(e.target.value)} disabled={busy} data-testid="connect-app-workspace">
              {app.workspaces.map((w) => (
                <option key={w.id} value={w.id}>
                  {w.name} ({ROLE_LABEL[w.role]})
                </option>
              ))}
            </Select>
          </Field>
          <fieldset className="flex flex-col gap-3">
            <legend className="mb-2 text-[13px] font-medium text-fg">The app can</legend>
            <label className="flex items-start gap-2.5 text-[13px]">
              <Checkbox className="mt-0.5" checked disabled />
              <span className="flex flex-col">
                <span className="text-fg">Read</span>
                <span className="text-xs text-fg-muted">See agents and their instructions, test results, the status and cost of runs, and setup status.</span>
              </span>
            </label>
            {asksBuild && (
              <label className="flex cursor-pointer items-start gap-2.5 text-[13px]">
                <Checkbox className="mt-0.5" checked={build} onCheckedChange={(v) => setBuild(v === true)} disabled={busy} data-testid="connect-app-build" />
                <span className="flex flex-col">
                  <span className="text-fg">Build</span>
                  <span className="text-xs text-fg-muted">
                    Create and change agents, and test them in dev. Tests use your model provider and the agent's tools.
                    {role === "viewer" && " As a viewer in this workspace you can't do this, so the app can't either."}
                  </span>
                </span>
              </label>
            )}
            {asksPublish && (
              <label className="flex cursor-pointer items-start gap-2.5 text-[13px]">
                <Checkbox className="mt-0.5" checked={publish && isAdmin} onCheckedChange={(v) => setPublish(v === true)} disabled={busy || !isAdmin} data-testid="connect-app-publish" />
                <span className="flex flex-col">
                  <span className="text-fg">Publish</span>
                  <span className="text-xs text-fg-muted">
                    Put agent versions in prod, where your users talk to them.
                    {!isAdmin && " Only admins of this workspace can allow this."}
                  </span>
                </span>
              </label>
            )}
          </fieldset>
        </div>
      )}

      {answer.isError && (
        <p role="alert" className="mt-4 text-[13px] text-danger">
          {reason(answer.error)}
        </p>
      )}
      <div className="mt-6 flex justify-end gap-2">
        <Button onClick={() => answer.mutate(false)} disabled={busy} data-testid="connect-app-cancel">
          Cancel
        </Button>
        <Button variant="primary" onClick={() => answer.mutate(true)} disabled={busy || !workspaceId} loading={busy && answer.variables === true} data-testid="connect-app-allow">
          Allow
        </Button>
      </div>
      <p className="mt-4 text-xs text-fg-muted">You can disconnect it at any time in Studio, under Developers → Connected apps.</p>
    </Frame>
  );
};
