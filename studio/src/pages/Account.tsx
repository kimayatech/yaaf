import React, { useEffect, useRef, useState } from "react";
import { Link, useSearch } from "@tanstack/react-router";
import { Building2, Loader2 } from "lucide-react";
import { useCurrentUser } from "../auth";
import { openAccountPage } from "../lib/account";
import { friendlyMessage } from "../lib/errors";
import { Button, EmptyState } from "../ui";

/** /account sends the organization's admins on to the operator's account page, so other sites can link to it. */
export const AccountPage: React.FC = () => {
  const me = useCurrentUser();
  const { next } = useSearch({ strict: false }) as { next?: string };
  const [error, setError] = useState("");
  const started = useRef(false);
  const open = () => {
    setError("");
    openAccountPage(me.orgId ?? "", next).then(
      // The browser's Back button should lead to Studio and not straight out of it again.
      () => window.history.replaceState(null, "", "/"),
      (e) => setError(friendlyMessage(e)),
    );
  };
  useEffect(() => {
    if (!me.accountPage || started.current) return;
    started.current = true;
    open();
  });

  if (!me.accountPage || error) {
    return (
      <EmptyState
        icon={<Building2 />}
        title={error ? `Couldn't open ${me.accountPage}` : "There's no account page for you here"}
        description={error || "It opens for admins of an organization that has one. If you belong to several organizations, switch to a workspace of the right one first."}
        action={
          error ? (
            <Button variant="primary" onClick={open}>
              Try again
            </Button>
          ) : (
            <Button asChild variant="primary">
              <Link to="/">Back to Home</Link>
            </Button>
          )
        }
      />
    );
  }
  return (
    <div className="flex h-full items-center justify-center gap-2 text-[13px] text-fg-muted" role="status">
      <Loader2 className="size-5 animate-spin" aria-hidden />
      Opening {me.accountPage}…
    </div>
  );
};
