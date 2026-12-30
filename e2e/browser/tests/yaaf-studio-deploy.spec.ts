import { expect, test } from "@playwright/test";
import { createAgent, deleteAgent, getAgent, publishExternally, uniqueName } from "./studio-helpers";

// (c) Promoting to production needs a release note and the agent name typed to confirm.
test("prod promotion requires a release note and typed confirmation", async ({ page, request }) => {
  const name = uniqueName("e2e-deploy");
  const agent = await createAgent(request, name);
  try {
    // v2 lands in dev automatically when published.
    await publishExternally(request, agent.id, (s) => {
      s.instructions.system = "Version two.";
    });

    await page.goto(`/agents/${agent.id}/deploy`);
    await page.getByTestId("promote-prod-btn").click();
    const dialog = page.getByTestId("promote-dialog");
    await expect(dialog).toBeVisible();
    const confirm = page.getByTestId("promote-confirm");
    await expect(confirm).toBeDisabled();

    // A note alone is not enough for production.
    await page.getByTestId("promote-note").fill("Ship version two");
    await expect(confirm).toBeDisabled();

    // The wrong name keeps it disabled; the agent's name enables it.
    const typed = page.getByTestId("promote-confirm-input");
    await typed.fill("not-the-name");
    await expect(confirm).toBeDisabled();
    await typed.fill(name);
    await expect(confirm).toBeEnabled();

    // Clearing the note disables it again.
    await page.getByTestId("promote-note").fill("   ");
    await expect(confirm).toBeDisabled();
    await page.getByTestId("promote-note").fill("Ship version two");

    await confirm.click();
    await expect(dialog).toHaveCount(0);
    await expect(page.getByTestId("env-card-prod")).toContainText("v2");

    const rec = await getAgent(request, agent.id);
    expect(rec.environments?.prod).toBe(2);
  } finally {
    await deleteAgent(request, agent.id);
  }
});

test("typing prod also confirms a production promotion", async ({ page, request }) => {
  const agent = await createAgent(request, uniqueName("e2e-deploy-prod"));
  try {
    await publishExternally(request, agent.id, (s) => {
      s.instructions.system = "Version two.";
    });
    await page.goto(`/agents/${agent.id}/deploy`);
    await page.getByTestId("promote-prod-btn").click();
    await page.getByTestId("promote-note").fill("First production release");
    await page.getByTestId("promote-confirm-input").fill("prod");
    await expect(page.getByTestId("promote-confirm")).toBeEnabled();
  } finally {
    await deleteAgent(request, agent.id);
  }
});

test("a prod schedule says when nothing is in prod to run", async ({ page, request }) => {
  const agent = await createAgent(request, uniqueName("e2e-schedule"));
  try {
    await page.goto(`/agents/${agent.id}/deploy`);
    await page.getByTestId("new-schedule-btn").click();
    await expect(page.getByTestId("new-schedule-dialog")).toContainText("This agent isn't in prod yet");
    await page.getByTestId("schedule-prompt-input").fill("Summarize the day.");
    await page.getByTestId("save-schedule-btn").click();
    const section = page.getByTestId("schedules-section");
    await expect(section).toContainText("Nothing in prod to run");
    const promoted = await request.post(`/v1/agents/${agent.id}/promote`, { data: { environment: "prod", version: 1 } });
    expect(promoted.ok()).toBeTruthy();
    await page.reload();
    await expect(section.locator("[data-testid^='schedule-row-']")).toHaveCount(1);
    await expect(section).not.toContainText("Nothing in prod to run");
  } finally {
    await deleteAgent(request, agent.id);
  }
});
