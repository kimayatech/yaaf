import { expect, test } from "@playwright/test";
import { deleteAgent, uniqueName, waitForShell } from "./studio-helpers";

// A template from the New agent page asks a few questions, shows what it will set up, and
// creates the agent with the answers filled in.
test("a template sets up an agent from a few answers", async ({ page }) => {
  const product = uniqueName("Acme");
  let agentId: string | undefined;
  let secondId: string | undefined;
  try {
    await page.goto("/agents/new?api=http://127.0.0.1:18080");
    await waitForShell(page);
    await expect(page.getByTestId("new-agent-template-blank")).toBeVisible();
    await page.getByTestId("new-agent-template-support-assistant").click();
    await page.getByTestId("wizard-next").click();
    await expect(page).toHaveURL(/\/agents\/templates\/support-assistant/);

    const setup = page.getByTestId("template-setup");
    await expect(setup.getByTestId("template-contents")).toContainText("assistant");
    // Nothing is planned, and nothing can be set up, before the required answer.
    await expect(page.getByTestId("template-plan-waiting")).toBeVisible();
    await expect(page.getByTestId("template-apply")).toBeDisabled();

    await page.getByTestId("template-q-product").fill(product);
    await page.getByTestId("template-harness").selectOption("demo");
    await expect(page.getByTestId("template-plan")).toContainText("the agent assistant");
    await page.getByTestId("template-apply").click();

    await expect(page).toHaveURL(/\/agents\/[^/]+\/build$/);
    agentId = page.url().match(/\/agents\/([^/]+)\/build$/)?.[1];
    await expect(page.getByTestId("spec-name-input")).toHaveValue(`${product} assistant`);
    await expect(page.getByTestId("agent-version-badge")).toHaveText(/^v\d+$/);

    // The template a second time makes a second agent. The first one stays as it is.
    await page.goto("/agents/templates/support-assistant?api=http://127.0.0.1:18080");
    const target = page.getByTestId("template-target");
    await expect(target).toHaveValue("");
    await expect(page.getByTestId("template-q-product")).toHaveValue("");
    await page.getByTestId("template-q-product").fill(`${product} two`);
    await page.getByTestId("template-harness").selectOption("demo");
    await expect(page.getByTestId("template-plan")).toContainText("Create the agent assistant");
    await expect(page.getByTestId("template-plan-previous")).toHaveCount(0);

    // Or the person changes the one they have, starting from their earlier answers.
    await target.selectOption({ label: `Update the one for ${product}` });
    await expect(page.getByTestId("template-q-product")).toHaveValue(product);
    await expect(page.getByTestId("template-plan-previous")).toBeVisible();
    await expect(page.getByTestId("template-apply")).toHaveText("Update");

    await target.selectOption("");
    await page.getByTestId("template-q-product").fill(`${product} two`);
    await expect(page.getByTestId("template-plan")).toContainText("Create the agent assistant");
    await page.getByTestId("template-apply").click();
    await expect(page).toHaveURL(/\/agents\/[^/]+\/build$/);
    secondId = page.url().match(/\/agents\/([^/]+)\/build$/)?.[1];
    expect(secondId).not.toBe(agentId);
    await expect(page.getByTestId("spec-name-input")).toHaveValue(`${product} two assistant`);
    const first = (await (await page.request.get(`http://127.0.0.1:18080/v1/agents/${agentId}`)).json()) as {
      latestVersion: number;
      versions: Record<string, { metadata: { name: string } }>;
    };
    expect(first.versions[String(first.latestVersion)].metadata.name).toBe(`${product} assistant`);
  } finally {
    if (agentId) await deleteAgent(page.request, agentId);
    if (secondId) await deleteAgent(page.request, secondId);
  }
});

// A template with tool servers says what the workspace still has to connect.
test("a template says which connections are still missing", async ({ page }) => {
  await page.goto("/agents/templates/scheduled-reporter?api=http://127.0.0.1:18080");
  await waitForShell(page);
  await expect(page.getByTestId("template-contents")).toContainText("switched off");
  await page.getByTestId("template-q-team").fill("Ops");
  await page.getByTestId("template-harness").selectOption("demo");
  await expect(page.getByTestId("template-plan")).toContainText("the schedule report");
  await expect(page.getByTestId("template-needs")).toContainText("linear");

  await page.goto("/agents/templates/no-such-template?api=http://127.0.0.1:18080");
  await expect(page.getByText("No such template")).toBeVisible();
});
