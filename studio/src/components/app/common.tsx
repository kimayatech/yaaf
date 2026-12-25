import React, { useMemo } from "react";
import { Link } from "@tanstack/react-router";
import type { AgentRecord, RunRecord } from "@yaaf-ai/react";
import { Lock } from "lucide-react";
import { activeSpecOf, useAgents } from "../../api/hooks";
import { roleHint, useCan } from "../../auth";
import type { Role } from "@yaaf-ai/react";
import { Badge, Tooltip, cn } from "../../ui";

/** Map of agent id → display name (includes archived agents so history stays readable). */
export function useAgentNames(): Record<string, string> {
  const agents = useAgents(true);
  return useMemo(() => {
    const m: Record<string, string> = {};
    for (const a of agents.data ?? []) m[a.id] = activeSpecOf(a)?.metadata.name ?? a.id;
    return m;
  }, [agents.data]);
}

export const AgentLink: React.FC<{ id: string; names: Record<string, string>; className?: string }> = ({ id, names, className }) => (
  <Link
    to="/agents/$agentId/build"
    params={{ agentId: id }}
    onClick={(e) => e.stopPropagation()}
    className={cn("truncate font-medium text-fg hover:text-accent-text hover:underline", className)}
  >
    {names[id] ?? id}
  </Link>
);

export const RunStatusBadge: React.FC<{ status: RunRecord["status"] | string }> = ({ status }) => {
  const tone = status === "completed" ? "success" : status === "failed" ? "danger" : status === "running" ? "info" : "neutral";
  return (
    <Badge tone={tone} dot>
      {status}
    </Badge>
  );
};

export const ENV_ORDER = ["dev", "prod"] as const;

export const EnvBadges: React.FC<{ agent: AgentRecord; className?: string }> = ({ agent, className }) => (
  <span className={cn("inline-flex items-center gap-1", className)} data-testid="env-badges">
    {ENV_ORDER.map((env) => {
      const v = agent.environments?.[env];
      return (
        <Badge key={env} tone={v ? (env === "prod" ? "success" : "info") : "outline"} className="font-mono">
          {env}: {v ? `v${v}` : "—"}
        </Badge>
      );
    })}
  </span>
);

/**
 * Wraps an action that needs a role: disabled with an explanatory tooltip when
 * the user lacks it. Works for buttons and for links (`<Button asChild><Link/>`):
 * a link is marked aria-disabled and its navigation is cancelled.
 */
export const RoleGate: React.FC<{
  min: Role;
  children: React.ReactElement<{ disabled?: boolean; "aria-disabled"?: boolean; onClickCapture?: React.MouseEventHandler }>;
}> = ({ min, children }) => {
  const can = useCan();
  if (can(min)) return children;
  return (
    <Tooltip content={roleHint(min)}>
      <span className="inline-flex" tabIndex={0} aria-label={roleHint(min)}>
        {React.cloneElement(children, {
          disabled: true,
          "aria-disabled": true,
          onClickCapture: (e: React.MouseEvent) => {
            e.preventDefault();
            e.stopPropagation();
          },
        })}
      </span>
    </Tooltip>
  );
};

export const ReadOnlyNotice: React.FC<{ min: Role; what: string }> = ({ min, what }) => {
  const can = useCan();
  if (can(min)) return null;
  return (
    <div className="flex items-center gap-2 rounded-sm border border-line bg-subtle px-3 py-2 text-[13px] text-fg-secondary">
      <Lock className="size-4 text-fg-muted" />
      <span>
        You can view {what}. {roleHint(min)} to make changes.
      </span>
    </div>
  );
};

export const SectionTitle: React.FC<{ children: React.ReactNode; actions?: React.ReactNode }> = ({ children, actions }) => (
  <div className="flex items-center justify-between gap-3">
    <h2 className="text-sm font-semibold text-fg">{children}</h2>
    {actions}
  </div>
);

export function clusterStatusTone(status: string): "success" | "warning" | "info" | "danger" {
  if (status === "online") return "success";
  if (status === "draining") return "warning";
  if (status === "provisioning") return "info";
  return "danger";
}

export function clusterModeLabel(mode: string): string {
  if (mode === "embedded") return "Embedded";
  if (mode === "managed-cloud") return "Cloud runtime";
  return "BYOC";
}
