import React from "react";
import { EvalsTable, NewEvalButton } from "../../components/app/evals";
import { useAgentWorkspace } from "./context";

export const AgentEvalsTab: React.FC = () => {
  const { agent } = useAgentWorkspace();
  return (
    <div className="h-full overflow-y-auto">
      <div className="mx-auto flex max-w-[1600px] flex-col gap-4 px-6 py-6">
        <div className="flex items-center justify-between gap-4">
          <p className="max-w-3xl text-[13px] text-fg-secondary">
            Run a set of test prompts against dev, prod, any version or another model, and compare pass rate, latency and cost before you promote.
          </p>
          <NewEvalButton agentId={agent.id} />
        </div>
        <EvalsTable agentId={agent.id} />
      </div>
    </div>
  );
};
