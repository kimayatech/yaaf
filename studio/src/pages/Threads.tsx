import React from "react";
import { useNavigate, useSearch } from "@tanstack/react-router";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { ThreadsTable } from "../components/app/tables";

export const ThreadsPage: React.FC = () => {
  const search = useSearch({ from: "/shell/threads" });
  const navigate = useNavigate({ from: "/threads" });
  return (
    <Page>
      <PageHeader title="Threads" description="Every conversation across Studio, your product, Slack and Teams. A thread continues when you switch harness." />
      <PageBody wide>
        <ThreadsTable filter={search} onFilterChange={(f) => void navigate({ search: f, replace: true })} />
      </PageBody>
    </Page>
  );
};
