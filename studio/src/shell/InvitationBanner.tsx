import React from "react";
import { Mail } from "lucide-react";
import type { Invitation } from "@yaaf-ai/react";
import { useAnswerInvitation } from "../api/hooks";
import { ROLE_LABEL, useCurrentUser } from "../auth";
import { useSwitchWorkspace } from "./useSwitchWorkspace";
import { friendlyMessage } from "../lib/errors";
import { Button, Collapse, useToast } from "../ui";

/** Pending workspace invitations. Anyone can invite anyone, so it leads with who sent it. */
export const InvitationBanner: React.FC = () => {
  const invitations = useCurrentUser().invitations ?? [];
  const answer = useAnswerInvitation();
  const toast = useToast();
  const switchTo = useSwitchWorkspace();

  const respond = (inv: Invitation, reply: "accept" | "decline") =>
    answer.mutate(
      { id: inv.id, answer: reply },
      {
        onSuccess: async () => {
          if (reply === "accept") {
            await switchTo(inv.workspaceId);
            toast({ title: `Joined ${inv.workspaceName}`, tone: "success" });
          } else {
            toast({ title: "Invitation declined", tone: "success" });
          }
        },
        onError: (e) => toast({ title: "Couldn't answer the invitation", description: friendlyMessage(e), tone: "danger" }),
      },
    );

  return (
    <Collapse open={invitations.length > 0}>
      <section aria-label="Workspace invitations" data-testid="invitations" className="border-b border-line bg-accent-subtle">
        {invitations.map((inv) => (
          <div key={inv.id} className="flex flex-wrap items-center gap-x-3 gap-y-2 px-6 py-2 text-[13px] text-fg">
            <Mail className="size-4 shrink-0 text-accent-text" aria-hidden />
            <span className="min-w-0 flex-1 break-words">
              <strong className="font-medium">{inv.invitedBy || "An administrator"}</strong> invited you to the workspace{" "}
              <strong className="font-medium">{inv.workspaceName}</strong>
              {inv.orgName ? ` (${inv.orgName})` : ""} as {ROLE_LABEL[inv.role]}.
            </span>
            <span className="flex items-center gap-2">
              <Button size="sm" variant="ghost" disabled={answer.isPending} onClick={() => respond(inv, "decline")}>
                Decline
              </Button>
              <Button size="sm" variant="primary" disabled={answer.isPending} onClick={() => respond(inv, "accept")}>
                Accept
              </Button>
            </span>
          </div>
        ))}
      </section>
    </Collapse>
  );
};
