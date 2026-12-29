import React, { useEffect, useState } from "react";
import { Gauge, X } from "lucide-react";
import { client } from "../api/client";
import { useCurrentUser } from "../auth";
import { openAccountPage } from "../lib/account";
import { friendlyMessage, isOrganizationLimit } from "../lib/errors";
import { Button, Collapse, useToast } from "../ui";

/** Shown to people who can open the account page after a request hit one of the organization's limits. */
export const LimitNotice: React.FC = () => {
  const me = useCurrentUser();
  const toast = useToast();
  const [message, setMessage] = useState("");
  const { accountPage } = me;
  useEffect(() => {
    client.onError = (err) => isOrganizationLimit(err) && setMessage(friendlyMessage(err));
    return () => {
      client.onError = undefined;
    };
  }, []);
  useEffect(() => setMessage(""), [me.orgId]);
  return (
    <Collapse open={Boolean(message && accountPage)}>
      <section role="status" data-testid="limit-notice" className="flex flex-wrap items-center gap-x-3 gap-y-2 border-b border-line bg-warning-subtle px-6 py-2 text-[13px] text-fg">
        <Gauge className="size-4 shrink-0 text-warning" aria-hidden />
        <span className="min-w-0 flex-1 break-words">{message}</span>
        <Button
          size="sm"
          variant="primary"
          data-testid="limit-notice-open"
          onClick={() =>
            void openAccountPage(me.orgId ?? "").catch((e) =>
              toast({ title: `Couldn't open ${accountPage}`, description: friendlyMessage(e), tone: "danger" }),
            )
          }
        >
          Open {accountPage}
        </Button>
        <Button size="sm" variant="ghost" aria-label="Dismiss" onClick={() => setMessage("")}>
          <X />
        </Button>
      </section>
    </Collapse>
  );
};
