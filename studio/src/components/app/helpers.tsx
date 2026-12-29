import React from "react";
import { Link } from "@tanstack/react-router";
import type { AgentRecord, AgentSpec } from "@yaaf-ai/react";
import { AlertTriangle } from "lucide-react";
import { activeSpecOf, useAgents } from "../../api/hooks";

export interface Helper {
  id: string;
  name: string;
}

/** The agents `spec` may call that have no version in prod. In prod, calls to them fail. */
export function unpublishedHelpers(spec: AgentSpec | undefined, agents: AgentRecord[] | undefined): Helper[] {
  const ids = new Set(spec?.tools?.builtIn?.delegateAgents ?? []);
  return (agents ?? []).filter((a) => ids.has(a.id) && !a.environments?.prod).map((a) => ({ id: a.id, name: activeSpecOf(a)?.metadata?.name || a.id }));
}

/** Names the helpers that `spec` can't call in prod, with a link to promote each. Renders nothing when there are none. */
export const UnpublishedHelpersNotice: React.FC<{ spec: AgentSpec | undefined; className?: string }> = ({ spec, className }) => {
  const agents = useAgents();
  const missing = unpublishedHelpers(spec, agents.data);
  if (missing.length === 0) return null;
  return (
    <div role="note" className={className} data-testid="unpublished-helpers">
      <div className="flex gap-2 rounded-sm border border-warning/40 bg-warning-subtle px-3 py-2 text-[13px] text-fg">
        <AlertTriangle className="mt-0.5 size-4 shrink-0 text-warning" aria-hidden />
        <span>
          {missing.map((h, i) => (
            <React.Fragment key={h.id}>
              {i > 0 && (i === missing.length - 1 ? " and " : ", ")}
              <Link to="/agents/$agentId/deploy" params={{ agentId: h.id }} className="font-medium underline">
                {h.name}
              </Link>
            </React.Fragment>
          ))}
          {missing.length === 1 ? " isn't in prod, so this agent can't call it there. Promote it to prod too." : " aren't in prod, so this agent can't call them there. Promote them to prod too."}
        </span>
      </div>
    </div>
  );
};
