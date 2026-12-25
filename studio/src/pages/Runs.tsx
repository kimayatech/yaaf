import React from "react";
import { useNavigate, useSearch } from "@tanstack/react-router";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { RunsTable } from "../components/app/tables";

export const RunsPage: React.FC = () => {
  const search = useSearch({ from: "/shell/runs" });
  const navigate = useNavigate({ from: "/runs" });
  return (
    <Page>
      <PageHeader title="Runs & traces" description="Each answered message is a run. Open one to see its full trace, tokens and cost." />
      <PageBody wide>
        <RunsTable filter={search} onFilterChange={(f) => void navigate({ search: f, replace: true })} />
      </PageBody>
    </Page>
  );
};
