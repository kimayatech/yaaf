import { expect, test, type Page } from "@playwright/test";

/** Shows Studio as an admin of a customer workspace sees it. The server itself runs in local mode. */
async function asCustomer(page: Page, extra: (workspace?: string) => Record<string, unknown> = () => ({})) {
  await page.route(
    (u) => u.pathname === "/v1/me",
    async (route) => {
      const res = await route.fetch();
      const me = await res.json();
      await route.fulfill({ json: { ...me, authMethod: "session", email: "bob@beta.test", isOperator: false, isOrgAdmin: false, ...extra(route.request().headers()["x-yaaf-workspace"]) } });
    },
  );
}

// Studio may still be loading when a test ends, and its answers come from handlers above.
test.afterEach(({ page }) => page.unrouteAll({ behavior: "ignoreErrors" }));

test("an invitation shows who sent it and can be accepted", async ({ page }) => {
  let pending = true;
  await asCustomer(page, (workspace) => ({
    ...(workspace === "ws_1" ? { workspace: { id: "ws_1", name: "Alpha" } } : {}),
    invitations: pending
      ? [{ id: "mem_1", workspaceId: "ws_1", workspaceName: "Alpha", orgName: "Alice", role: "developer", invitedBy: "alice@alpha.test", createdAt: new Date().toISOString() }]
      : [],
  }));
  const answers: string[] = [];
  await page.route("**/v1/invitations/**", async (route) => {
    answers.push(`${route.request().method()} ${new URL(route.request().url()).pathname}`);
    pending = false;
    await route.fulfill({ json: { status: "accepted", workspaceId: "ws_1", role: "developer" } });
  });

  await page.goto("/");
  const banner = page.getByTestId("invitations");
  await expect(banner).toContainText("alice@alpha.test invited you to the workspace Alpha (Alice) as Developer.");
  await banner.getByRole("button", { name: "Accept" }).click();
  await expect(banner).toHaveCount(0);
  // Studio moves to the workspace they joined.
  await expect(page.getByTestId("workspace-switcher")).toContainText("Alpha");
  await expect(page.getByTestId("toast").getByText("Joined Alpha")).toBeVisible();
  expect(answers).toEqual(["POST /v1/invitations/mem_1/accept"]);
});

test("customers get guided Kubernetes installs, and only organization admins add workspaces", async ({ page }) => {
  await asCustomer(page);
  await page.goto("/fleet");
  await page.getByTestId("deploy-cluster-btn").first().click();
  await expect(page.getByTestId("deploy-cluster-dialog")).toBeVisible();
  for (const target of ["gke-gvisor", "vertex-agent-engine", "kubernetes"]) {
    await page.getByTestId("deploy-target-select").selectOption(target);
    await expect(page.getByTestId("deploy-mode-cp")).toHaveCount(0);
    await expect(page.getByTestId("deploy-kubeconfig-input")).toHaveCount(0);
  }
  await expect(page.getByTestId("submit-deploy-cluster-btn")).toContainText("Generate install config");
  await page.keyboard.press("Escape");

  await page.getByTestId("workspace-switcher").click();
  await expect(page.getByTestId("new-workspace-btn")).toHaveCount(0);
});
