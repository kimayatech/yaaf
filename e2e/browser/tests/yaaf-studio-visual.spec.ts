import { expect, test, type Page } from "@playwright/test";

// (e) Visual snapshots of the Agents list and the agent workspace, light and dark.
//
// Baselines live in yaaf-studio-visual.spec.ts-snapshots/ and were rendered by CI's
// ubuntu-latest runner with Playwright's bundled Chromium. Pictures from another OS or
// browser build differ, so refresh them on CI: run the visual job, take the actual images
// from its "visual-results" artifact (or run --update-snapshots on ubuntu-latest), and
// commit them. Locally, other specs run with YAAF_VISUAL=0.
// The API is stubbed with fixed data so other tests' agents and versions don't change the
// pictures. Times are relative to "now" so relative labels ("3 hours ago") stay the same.

const AGENT_ID = "agt_visual_fixture";

function fixture() {
  const now = Date.now();
  const iso = (msAgo: number) => new Date(now - msAgo).toISOString();
  const spec = (version: number, model: string) => ({
    metadata: { id: AGENT_ID, name: "support-triage", description: "Routes support tickets and drafts first replies", version },
    instructions: { system: "You triage support tickets. Be concise and cite the help center." },
    runtime: { harness: "claude-agent-sdk", model },
    tools: { builtIn: { memory: true, workspace: { enabled: false } } },
    policies: { approvals: { requireApprovalFor: ["zendesk:close_ticket"] } },
    channels: { web: true, slack: true },
  });
  const record = {
    id: AGENT_ID,
    latestVersion: 2,
    environments: { dev: 2, prod: 1 },
    versions: { "1": spec(1, "claude-sonnet-4-6"), "2": spec(2, "claude-opus-4-1") },
    versionMeta: {
      "1": { version: 1, createdAt: iso(3 * 86400e3), author: "dana@example.com", note: "Created" },
      "2": { version: 2, createdAt: iso(3 * 3600e3), author: "dana@example.com", note: "Bigger model" },
    },
    deployments: [],
    owner: "dana@example.com",
    createdAt: iso(3 * 86400e3),
    updatedAt: iso(3 * 3600e3),
  };
  const second = {
    ...record,
    id: "agt_visual_fixture_2",
    latestVersion: 1,
    environments: { dev: 1 },
    versions: { "1": { ...spec(1, "gpt-4.1"), metadata: { name: "release-notes", description: "Writes release notes from merged PRs", version: 1 }, runtime: { harness: "openai-agents-sdk", model: "gpt-4.1" } } },
    updatedAt: iso(2 * 86400e3),
  };
  return { record, list: [record, second] };
}

async function stubApi(page: Page) {
  const { record, list } = fixture();
  await page.route(/\/v1\/agents(\?.*)?$/, (route) =>
    route.request().method() === "GET" ? route.fulfill({ json: { agents: list } }) : route.continue(),
  );
  await page.route(new RegExp(`/v1/agents/${AGENT_ID}$`), (route) =>
    route.request().method() === "GET" ? route.fulfill({ json: record }) : route.continue(),
  );
  await page.route(/\/v1\/threads(\?.*)?$/, (route) => route.fulfill({ json: { threads: [], total: 0 } }));
}

for (const scheme of ["light", "dark"] as const) {
  test.describe(`${scheme} theme`, () => {
    test.use({ colorScheme: scheme, viewport: { width: 1440, height: 900 } });

    test(`agents list (${scheme})`, async ({ page }) => {
      await stubApi(page);
      await page.goto("/agents");
      await expect(page.locator("html")).toHaveAttribute("data-yaaf-theme", scheme);
      await expect(page.getByTestId("agent-row")).toHaveCount(2);
      await expect(page).toHaveScreenshot(`agents-list-${scheme}.png`, { animations: "disabled", maxDiffPixelRatio: 0.01 });
    });

    test(`agent workspace (${scheme})`, async ({ page }) => {
      await stubApi(page);
      await page.goto(`/agents/${AGENT_ID}/build`);
      await expect(page.locator("html")).toHaveAttribute("data-yaaf-theme", scheme);
      await expect(page.getByTestId("spec-name-input")).toHaveValue("support-triage");
      await expect(page.getByTestId("system-prompt-input")).toContainText("You triage support tickets");
      await expect(page).toHaveScreenshot(`agent-workspace-${scheme}.png`, {
        animations: "disabled",
        maxDiffPixelRatio: 0.01,
        // Health and cluster status come from the live server.
        mask: [page.getByTestId("runtime-status")],
      });
    });
  });
}
