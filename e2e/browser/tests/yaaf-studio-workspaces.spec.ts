import { expect, test } from "@playwright/test";

test("create a workspace from sidebar switcher, isolate agents, rename and delete it", async ({ page }) => {
  await page.goto("/agents");
  await expect(page.getByTestId("agent-row").first()).toBeVisible();

  // 1. Open workspace switcher and create a new workspace.
  await page.getByTestId("workspace-switcher").click();
  await page.getByTestId("new-workspace-btn").click();
  await expect(page.getByTestId("create-workspace-dialog")).toBeVisible();

  await page.getByTestId("new-workspace-name").fill("Acme Engineering");
  await expect(page.getByTestId("new-workspace-id")).toHaveValue("acme-engineering");
  await page.getByTestId("create-workspace-submit").click();

  // Switcher updates to the newly created workspace.
  await expect(page.getByTestId("workspace-switcher")).toContainText("Acme Engineering");

  // 2. Agents list in the new workspace is isolated (does not show default's ops-copilot).
  await page.goto("/agents");
  await expect(page.getByTestId("agent-row")).toHaveCount(0);

  // 3. Switch back to Default workspace and verify ops-copilot is still there.
  await page.getByTestId("workspace-switcher").click();
  await page.getByTestId("workspace-option-default").click();
  await expect(page.getByTestId("workspace-switcher")).toContainText("Default workspace");
  await page.goto("/agents");
  await expect(page.getByTestId("agent-row").first()).toBeVisible();

  // 4. Switch back to Acme Engineering, rename it in Settings, then delete it.
  await page.getByTestId("workspace-switcher").click();
  await page.getByTestId("workspace-option-acme-engineering").click();
  await expect(page.getByTestId("workspace-switcher")).toContainText("Acme Engineering");

  await page.goto("/settings");
  await expect(page.getByTestId("workspace-name-input")).toHaveValue("Acme Engineering");
  await page.getByTestId("workspace-name-input").fill("Acme Platform");
  await page.getByTestId("workspace-save").click();
  await expect(page.getByTestId("workspace-switcher")).toContainText("Acme Platform");

  await page.getByTestId("delete-workspace-btn").click();
  await page.getByTestId("confirm-delete-workspace-btn").click();
  await expect(page.getByTestId("workspace-switcher")).toContainText("Default workspace");
});
