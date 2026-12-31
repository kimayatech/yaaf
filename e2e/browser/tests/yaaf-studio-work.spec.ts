import { expect, test } from "@playwright/test";
import { createAgent, deleteAgent, uniqueName } from "./studio-helpers";

test("someone starts a piece of work, follows its tasks and closes it", async ({ page, request }) => {
  const name = uniqueName("e2e-lead");
  const agent = await createAgent(request, name);
  try {
    await page.goto("/work");
    await page.getByTestId("new-work-btn").click();
    const dialog = page.getByTestId("new-work-dialog");
    await expect(page.getByTestId("start-work-btn")).toBeDisabled();
    await dialog.getByLabel("Lead agent").selectOption({ label: name });
    // The simulated model calls the tools that it is told to.
    const task = (title: string) => `start_task ${JSON.stringify({ agentId: agent.id, title, prompt: `Write the ${title} export` })}`;
    await dialog.getByLabel("What should it do?").fill(`call tools: ${task("CSV")} ;; ${task("PDF")} ;; end`);
    await dialog.getByLabel("Title").fill(`${name} exports`);
    await dialog.getByLabel("Cost limit in USD").fill("5");
    await page.getByTestId("start-work-btn").click();

    await expect(page).toHaveURL(/\/work\/work_/);
    await expect(page.getByTestId("work-status")).toHaveText("Ready");
    const tasks = page.getByTestId("work-task");
    await expect(tasks).toHaveCount(2);
    await expect(tasks.first()).toContainText("completed");
    await tasks.first().getByText("CSV", { exact: true }).click();
    await expect(tasks.first()).toContainText("Write the CSV export");
    await expect(tasks.first().getByTestId("work-step")).toHaveCount(1);
    await expect(tasks.first().getByRole("link", { name: "Open the run" })).toHaveAttribute("href", /\/runs\/run_/);
    await expect(page.locator("body")).toContainText("$5.00");

    await page.getByLabel("Message to the lead agent").fill("Now say hello");
    await page.getByTestId("work-send").click();
    await expect(page.getByTestId("work-message")).toHaveCount(2);
    await expect(page.locator("body")).toContainText("Acknowledged: Now say hello");

    await page.getByTestId("nav-work").click();
    const card = page.getByTestId("work-card").filter({ hasText: `${name} exports` });
    await expect(page.getByRole("region", { name: "Ready" }).filter({ has: card })).toContainText("2 of 2 tasks");
    await card.click();
    await page.getByTestId("work-done").click();
    await expect(page.getByTestId("work-status")).toHaveText("Done");
    await expect(page.getByTestId("work-done")).toBeHidden();
    await page.getByTestId("nav-work").click();
    await expect(page.getByRole("region", { name: "Closed" }).filter({ has: card })).toBeVisible();
  } finally {
    await deleteAgent(request, agent.id);
  }
});

test("a trigger's events about one thing go to one piece of work", async ({ page, request }) => {
  const agent = await createAgent(request, uniqueName("e2e-work-trigger"));
  try {
    await page.goto(`/agents/${agent.id}/deploy`);
    await page.getByTestId("new-trigger-btn").click();
    const dialog = page.getByTestId("trigger-dialog");
    await dialog.getByLabel("Name").fill("Tickets");
    await dialog.getByLabel("Prompt").fill("Solve ticket {{ticket.id}}.");
    await dialog.getByLabel("Environment").selectOption("dev");
    await dialog.getByRole("switch", { name: "Start a piece of work" }).click();
    await dialog.getByLabel("Field that tells work apart").fill("ticket.id");
    await dialog.getByLabel("Field with the title").fill("ticket.subject");
    await page.getByTestId("save-trigger-btn").click();
    await page.getByTestId("trigger-secret-dialog").getByRole("button", { name: "Done" }).click();
    const section = page.getByTestId("triggers-section");
    await expect(section.getByText("Work", { exact: true })).toBeVisible();

    await section.getByRole("button", { name: "Edit trigger Tickets" }).click();
    await expect(dialog.getByLabel("Field that tells work apart")).toHaveValue("ticket.id");
    await page.getByTestId("save-trigger-btn").click();
    await expect(dialog).toBeHidden();
    const res = await (await request.get(`/v1/triggers?agentId=${agent.id}`)).json();
    expect(res.triggers[0].work).toMatchObject({ about: "ticket.id", title: "ticket.subject", limits: { maxTasks: 20 } });
  } finally {
    await deleteAgent(request, agent.id);
  }
});

test("a viewer sees what a check said, and addresses of strangers aren't links", async ({ page }) => {
  const at = new Date().toISOString();
  const url = "https://github.com/acme/shop/pull/7";
  await page.route("**/v1/work/work_x", (r) =>
    r.fulfill({
      json: {
        id: "work_x", agentId: "agt_x", title: "Fix the export", status: "needs_you", reason: "1 task failed, and the lead agent started no other.", costUsd: 1.5, endUserId: "u",
        about: "javascript:alert(1)", limits: { maxTasks: 20, maxParallel: 5, maxRounds: 3 }, createdAt: at, updatedAt: at, messages: [{ id: "msg-1", text: "Fix it", at, event: "job_1" }],
        pullRequests: [{ url, repository: "https://github.com/acme/shop", title: "Fix it", taskId: "task_1", state: "merged" }],
        tasks: [{ id: "task_1", agentId: "agt_x", title: "Fix", prompt: "Fix it", branch: "yaaf/1-2", status: "failed", error: "Checks still fail", createdAt: at }],
        steps: [{ id: "task_1-1", taskId: "task_1", runId: "run_1", status: "completed", costUsd: 1, createdAt: at, checks: [{ name: "Tests", passed: false, output: "2 of 40 failed" }] }],
      },
    }),
  );
  await page.goto("/work/work_x");
  await expect(page.getByTestId("work-reason")).toContainText("1 task failed");
  const task = page.getByTestId("work-task");
  await expect(task).toContainText("yaaf/1-2");
  await task.getByTestId("work-check").getByText("Tests failed").click();
  await expect(task).toContainText("2 of 40 failed");
  await expect(page.getByTestId("work-pull-requests").getByRole("link")).toHaveAttribute("href", url);
  await expect(page.getByTestId("work-pull-requests")).toContainText("Merged");
  await expect(page.locator("body")).toContainText("javascript:alert(1)");
  await expect(page.locator('a[href^="javascript"]')).toHaveCount(0);
  await expect(page.getByTestId("work-message")).toContainText("An event");
});
