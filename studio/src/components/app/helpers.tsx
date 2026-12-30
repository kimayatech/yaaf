import React from "react";
import { Link } from "@tanstack/react-router";
import type { AgentRecord, AgentSpec } from "@yaaf-ai/react";
import { AlertTriangle } from "lucide-react";
import { activeSpecOf, useAgents } from "../../api/hooks";
import { useCan } from "../../auth";

export interface Helper {
  id: string;
  name: string;
  archived: boolean;
}

/** The agents `spec` may call that are archived or have no version in prod. In prod, calls to them fail. `agents` should include archived ones. */
export function unavailableHelpers(spec: AgentSpec | undefined, agents: AgentRecord[] | undefined): Helper[] {
  const ids = new Set(spec?.tools?.builtIn?.delegateAgents ?? []);
  return (agents ?? [])
    .filter((a) => ids.has(a.id) && (a.archived || !a.environments?.prod))
    .map((a) => ({ id: a.id, name: activeSpecOf(a)?.metadata?.name || a.id, archived: !!a.archived }));
}

const Names: React.FC<{ helpers: Helper[] }> = ({ helpers }) => (
  <>
    {helpers.map((h, i) => (
      <React.Fragment key={h.id}>
        {i > 0 && (i === helpers.length - 1 ? " and " : ", ")}
        <Link to={h.archived ? "/agents/$agentId/settings" : "/agents/$agentId/deploy"} params={{ agentId: h.id }} className="font-medium underline">
          {h.name}
        </Link>
      </React.Fragment>
    ))}
  </>
);

/** Names the helpers that `spec` can't call in prod, with links to fix each. Renders nothing when there are none. */
export const UnavailableHelpersNotice: React.FC<{ spec: AgentSpec | undefined }> = ({ spec }) => {
  const missing = unavailableHelpers(spec, useAgents(true).data);
  const canPromote = useCan()("admin");
  if (missing.length === 0) return null;
  const drafts = missing.filter((h) => !h.archived);
  const archived = missing.filter((h) => h.archived);
  return (
    <div role="note" className="flex gap-2 rounded-sm border border-warning/40 bg-warning-subtle px-3 py-2 text-[13px] text-fg" data-testid="unavailable-helpers">
      <AlertTriangle className="mt-0.5 size-4 shrink-0 text-warning" aria-hidden />
      <div className="flex flex-col gap-1">
        {drafts.length > 0 && (
          <p>
            <Names helpers={drafts} />
            {drafts.length === 1 ? " isn't in prod, so this agent can't call it there." : " aren't in prod, so this agent can't call them there."}
            {canPromote ? ` Promote ${drafts.length === 1 ? "it" : "them"} to prod too.` : ` An admin can promote ${drafts.length === 1 ? "it" : "them"}.`}
          </p>
        )}
        {archived.length > 0 && (
          <p>
            <Names helpers={archived} />
            {archived.length === 1 ? " is archived, so this agent can't call it." : " are archived, so this agent can't call them."}
          </p>
        )}
      </div>
    </div>
  );
};
