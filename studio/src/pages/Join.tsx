import React from "react";
import { useMutation, useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { Loader2 } from "lucide-react";
import type { Invitation } from "@yaaf-ai/react";
import { client } from "../api/client";
import { ROLE_LABEL } from "../auth";
import { friendlyMessage, isNotFound } from "../lib/errors";
import { Button } from "../ui";

const Frame: React.FC<{ children: React.ReactNode }> = ({ children }) => (
  <main className="flex min-h-full items-center justify-center bg-canvas px-4 py-12">
    <div className="w-full max-w-md rounded-md border border-line bg-surface p-6 shadow-sm" data-testid="join">
      {children}
    </div>
  </main>
);

/** What someone was invited to: "Acme", or the workspace where the organization has no name to show. */
const invitedTo = (inv: Invitation) => inv.orgName || inv.workspaceName;

/** Where a first sign-in goes when there are invitations. There is no account yet: the answer decides which one. */
export const JoinPage: React.FC = () => {
  const q = useQuery({ queryKey: ["joining"], queryFn: () => client.getJoining(), retry: false, refetchOnWindowFocus: false });
  const join = useMutation({
    mutationFn: (invitationId?: string) => client.join(invitationId),
    onSuccess: ({ returnTo }) => window.location.replace(returnTo),
    // It may have been withdrawn since the page loaded.
    onError: () => void q.refetch(),
  });
  // Stay busy after a success too: the browser is on its way to Studio.
  const busy = join.isPending || join.isSuccess;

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
        <h1 className="text-lg font-semibold text-fg">{isNotFound(q.error) ? "Sign in again" : "Couldn't load your invitations"}</h1>
        <p className="mb-5 mt-1 text-[13px] text-fg-secondary">
          {isNotFound(q.error) ? "This page works for 15 minutes after you sign in. Invitations you haven't answered are still open." : friendlyMessage(q.error)}
        </p>
        <Button asChild variant="primary">
          <Link to="/signin">Go to sign-in</Link>
        </Button>
      </Frame>
    );
  }

  const { email, invitations } = q.data;
  const [first] = invitations;
  return (
    <Frame>
      <h1 className="text-lg font-semibold text-fg">
        {invitations.length === 1 ? `Join ${invitedTo(first)}` : invitations.length ? "Choose where to join" : "You have no open invitations"}
      </h1>
      <p className="mt-1 text-[13px] text-fg-secondary">
        You're signing in as <span className="font-medium text-fg">{email}</span>.
      </p>
      {join.isError && (
        <p role="alert" className="mt-3 text-[13px] text-danger">
          {isNotFound(join.error) ? "That invitation was withdrawn." : friendlyMessage(join.error)}
        </p>
      )}
      <ul className="mt-5 flex flex-col gap-3">
        {invitations.map((inv) => (
          <li key={inv.id} className="flex items-center gap-3 rounded-sm border border-line px-3 py-2.5" data-testid={`join-${inv.id}`}>
            <span className="min-w-0 flex-1 text-[13px]">
              <span className="block break-words font-medium text-fg">{invitedTo(inv)}</span>
              <span className="block break-words text-xs text-fg-muted">
                {inv.invitedBy || "An administrator"} invited you to {inv.workspaceName} as {ROLE_LABEL[inv.role]}
              </span>
            </span>
            <Button variant="primary" size="sm" disabled={busy} loading={busy && join.variables === inv.id} onClick={() => join.mutate(inv.id)}>
              Join
            </Button>
          </li>
        ))}
      </ul>
      <Button variant="ghost" className="mt-4 w-full" disabled={busy} loading={busy && !join.variables} onClick={() => join.mutate(undefined)} data-testid="join-own">
        {invitations.length ? "Create my own organization instead" : "Create my own organization"}
      </Button>
    </Frame>
  );
};
