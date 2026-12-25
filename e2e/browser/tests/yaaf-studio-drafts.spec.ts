import { expect, test } from "@playwright/test";
import { createAgent, deleteAgent, getAgent, publishExternally, uniqueName } from "./studio-helpers";

// (a) A draft survives a newer version being published by someone else.
test.describe("draft safety", () => {
  let agentId: string | undefined;
  test.afterEach(async ({ request }) => deleteAgent(request, agentId));

  test("keeps unsaved edits when a newer version is published, and publishes on top of it", async ({ page, request }) => {
    test.setTimeout(90_000);
    const agent = await createAgent(request, uniqueName("e2e-draft"));
    agentId = agent.id;

    await page.goto(`/agents/${agent.id}/build`);
    const desc = page.getByTestId("spec-desc-input");
    await expect(desc).toBeVisible();
    await desc.fill("My unsaved description");
    await expect(page.getByTestId("draft-indicator")).toBeVisible();
    await expect(page.getByTestId("draft-bar")).toBeVisible();

    // Someone else publishes v2 while the draft is open.
    await publishExternally(request, agent.id, (s) => {
      s.instructions.system = "Updated by a teammate.";
    });

    // The workspace polls the agent; the banner appears and the draft is untouched.
    const banner = page.getByTestId("newer-version-banner");
    await expect(banner).toBeVisible({ timeout: 30_000 });
    await expect(banner).toContainText("v2");
    await expect(desc).toHaveValue("My unsaved description");

    // Keep editing, then publish: the new version goes on top of v2.
    await page.getByTestId("keep-editing").click();
    await expect(banner).toHaveCount(0);
    await expect(desc).toHaveValue("My unsaved description");
    await page.getByTestId("save-version-btn").click();
    await page.getByTestId("publish-note").fill("My change after v2");
    await page.getByTestId("publish-confirm").click();
    await expect(page.getByTestId("publish-dialog")).toHaveCount(0);
    await expect(page.getByTestId("agent-version-badge")).toHaveText("v3");
    await expect(page.getByTestId("draft-indicator")).toHaveCount(0);

    const rec = await getAgent(request, agent.id);
    expect(rec.latestVersion).toBe(3);
    expect(rec.versions["3"].metadata.description).toBe("My unsaved description");
  });

  test("discarding the draft loads the newer version", async ({ page, request }) => {
    test.setTimeout(90_000);
    const agent = await createAgent(request, uniqueName("e2e-discard"));
    agentId = agent.id;

    await page.goto(`/agents/${agent.id}/build`);
    const desc = page.getByTestId("spec-desc-input");
    await desc.fill("Throwaway edit");

    await publishExternally(request, agent.id, (s) => {
      s.metadata.description = "Teammate's description";
    });
    await expect(page.getByTestId("newer-version-banner")).toBeVisible({ timeout: 30_000 });
    await page.getByTestId("load-newer-version").click();

    await expect(desc).toHaveValue("Teammate's description");
    await expect(page.getByTestId("agent-version-badge")).toHaveText("v2");
    await expect(page.getByTestId("draft-indicator")).toHaveCount(0);
  });

  test("a clean draft follows a newer version silently", async ({ page, request }) => {
    test.setTimeout(90_000);
    const agent = await createAgent(request, uniqueName("e2e-clean"));
    agentId = agent.id;

    await page.goto(`/agents/${agent.id}/build`);
    await expect(page.getByTestId("agent-version-badge")).toHaveText("v1");
    await publishExternally(request, agent.id, (s) => {
      s.metadata.description = "Newer description";
    });
    await expect(page.getByTestId("spec-desc-input")).toHaveValue("Newer description", { timeout: 30_000 });
    await expect(page.getByTestId("newer-version-banner")).toHaveCount(0);
  });
});
