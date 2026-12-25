import React from "react";
import { Link } from "@tanstack/react-router";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { EvalsTable, NewEvalButton } from "../components/app/evals";

export const EvalsPage: React.FC = () => (
  <Page>
    <PageHeader
      title="Evals"
      description={
        <>
          Test sets run against versions, environments and models. Start one here or from an agent's Evals tab, or run <span className="font-mono">yaaf eval</span> in CI.{" "}
          <Link to="/developers" search={{ tab: "docs" }} className="text-accent-text hover:underline">
            CLI docs
          </Link>
        </>
      }
      actions={<NewEvalButton />}
    />
    <PageBody wide>
      <EvalsTable />
    </PageBody>
  </Page>
);
