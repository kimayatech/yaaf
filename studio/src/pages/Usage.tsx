import React from "react";
import { Link } from "@tanstack/react-router";
import { Gauge } from "lucide-react";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { useSpend } from "../api/hooks";
import { Button } from "../ui";
import { usd } from "../lib/format";
const UsageDashboard = React.lazy(() => import("../components/app/UsageDashboard").then((m) => ({ default: m.UsageDashboard })));

const BudgetBanner: React.FC = () => {
  const spend = useSpend();
  const s = spend.data;
  if (!s || s.monthlyBudgetUsd <= 0) return null;
  const pct = Math.min(100, (s.spentThisMonthUsd / s.monthlyBudgetUsd) * 100);
  const tone = pct >= 100 ? "border-danger/40 bg-danger-subtle" : pct >= 80 ? "border-warning/40 bg-warning-subtle" : "border-line bg-surface";
  return (
    <div className={`flex flex-wrap items-center gap-4 rounded-md border px-4 py-3 text-[13px] ${tone}`} data-testid="budget-banner">
      <span className="font-medium text-fg">Monthly budget</span>
      <span className="h-1.5 w-48 overflow-hidden rounded-full bg-subtle">
        <span className={pct >= 100 ? "block h-full bg-danger" : pct >= 80 ? "block h-full bg-warning" : "block h-full bg-accent"} style={{ width: `${pct}%` }} />
      </span>
      <span className="tabular-nums text-fg-secondary">
        {usd(s.spentThisMonthUsd)} of {usd(s.monthlyBudgetUsd)} this month
        {pct >= 100 ? ": new runs are stopped until next month or until the budget is raised." : ""}
      </span>
    </div>
  );
};

export const UsagePage: React.FC = () => (
  <Page>
    <PageHeader
      title="Usage & cost"
      description="Runs, tokens and estimated spend across agents, harnesses, models and clusters."
      actions={
        <Button asChild data-testid="usage-limits-link">
          <Link to="/settings" search={{ tab: "limits" }}>
            <Gauge /> Limits & budget
          </Link>
        </Button>
      }
    />
    <PageBody wide>
      <BudgetBanner />
      <React.Suspense fallback={null}>
        <UsageDashboard />
      </React.Suspense>
    </PageBody>
  </Page>
);
