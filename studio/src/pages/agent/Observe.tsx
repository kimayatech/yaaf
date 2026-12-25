import React from "react";
import { ThreadsTable, RunsTable } from "../../components/app/tables";
const UsageDashboard = React.lazy(() => import("../../components/app/UsageDashboard").then((m) => ({ default: m.UsageDashboard })));
import { useAgentWorkspace } from "./context";

const Wrap: React.FC<{ children: React.ReactNode }> = ({ children }) => (
  <div className="h-full overflow-y-auto">
    <div className="mx-auto flex max-w-[1600px] flex-col gap-6 px-6 py-6">{children}</div>
  </div>
);

export const AgentThreadsTab: React.FC = () => {
  const { agent } = useAgentWorkspace();
  return (
    <Wrap>
      <ThreadsTable filter={{ agentId: agent.id }} hideAgent />
    </Wrap>
  );
};

export const AgentRunsTab: React.FC = () => {
  const { agent } = useAgentWorkspace();
  return (
    <Wrap>
      <RunsTable filter={{ agentId: agent.id }} hideAgent />
    </Wrap>
  );
};

export const AgentUsageTab: React.FC = () => {
  const { agent } = useAgentWorkspace();
  return (
    <Wrap>
      <React.Suspense fallback={null}><UsageDashboard agentId={agent.id} /></React.Suspense>
    </Wrap>
  );
};
