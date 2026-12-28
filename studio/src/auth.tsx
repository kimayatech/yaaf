import React, { createContext, useContext } from "react";
import type { Me, Role } from "@yaaf-ai/react";

const RANK: Record<Role, number> = { metering: -1, viewer: 1, developer: 2, admin: 3 };

const MeContext = createContext<Me | null>(null);

export const MeProvider: React.FC<{ me: Me; children: React.ReactNode }> = ({ me, children }) => (
  <MeContext.Provider value={me}>{children}</MeContext.Provider>
);

export function useCurrentUser(): Me {
  const me = useContext(MeContext);
  if (!me) throw new Error("useCurrentUser must be used inside <MeProvider>");
  return me;
}

/** Role check: can("developer") is true for developers and admins. */
export function useCan(): (min: Role) => boolean {
  const me = useContext(MeContext);
  return (min: Role) => (me ? RANK[me.principal.role] >= RANK[min] : false);
}

/** True when the signed-in principal belongs to the operator ("default") workspace. */
export function useIsOperator(): boolean {
  const me = useContext(MeContext);
  return me ? me.isOperator !== false : false;
}

export const ROLE_LABEL: Record<Role, string> = { admin: "Admin", developer: "Developer", viewer: "Viewer", metering: "Metering" };
export const ROLE_DESCRIPTION: Record<Role, string> = {
  admin: "Manage members, SSO, API keys, deployments and audit",
  developer: "Build, test and publish agents",
  viewer: "Read-only access to agents, threads and usage",
  metering: "Read organizations' usage and set their limits",
};

/** Explains why an action is unavailable instead of silently disabling it. */
export function roleHint(min: Role): string {
  return `Requires the ${ROLE_LABEL[min]} role`;
}
