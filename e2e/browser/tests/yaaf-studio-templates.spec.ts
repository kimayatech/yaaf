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

    // Or the person changes the one they have, starting from their earlier answers and
    // from the harness its agent runs on.
    await target.selectOption({ label: `Update the one for ${product}` });
    await expect(page.getByTestId("template-q-product")).toHaveValue(product);
    await expect(page.getByTestId("template-harness")).toHaveValue("demo");
    await expect(page.getByTestId("template-plan-previous")).toBeVisible();
    await expect(page.getByTestId("template-apply")).toHaveText("Update");

    await target.selectOption("");
    await expect(page.getByTestId("template-q-product")).toHaveValue("");
    await page.getByTestId("template-q-product").fill(`${product} two`);
    await expect(page.getByTestId("template-plan")).toContainText("Create the agent assistant");
    await expect(page.getByTestId("template-plan-previous")).toHaveCount(0);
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

// A setup that stops halfway is on record under the name that was sent. The next press
// finishes that one, also when the person had chosen "Set up another one" themselves.
test("a setup that stopped halfway is finished, not started again under a new name", async ({ page }) => {
  const earlier = { name: "support-assistant", version: "1.0.0", answers: { product: "Earlier" }, agents: {}, schedules: {}, appliedAt: "", createdAt: "" };
  let stopped = false;
  const sent: string[] = [];
  await page.route("**/v1/bundles", (route) =>
    route.fulfill({
      json: { bundles: stopped ? [earlier, { ...earlier, name: "support-assistant-2", version: "", incomplete: true, answers: { product: "Later" } }] : [earlier] },
    }),
  );
  await page.route("**/v1/bundles/apply", async (route) => {
    const body = route.request().postDataJSON() as { dryRun?: boolean; bundle: { name: string } };
    if (body.dryRun) return route.continue();
    sent.push(body.bundle.name);
    stopped = true;
    return route.fulfill({ status: 500, json: { error: "the apply stopped halfway" } });
  });

  await page.goto("/agents/templates/support-assistant?api=http://127.0.0.1:18080");
  await waitForShell(page);
  const target = page.getByTestId("template-target");
  await target.selectOption({ label: "Update the one for Earlier" });
  await target.selectOption("");
  await page.getByTestId("template-q-product").fill("Later");
  await page.getByTestId("template-harness").selectOption("demo");
  await expect(page.getByTestId("template-plan")).toContainText("Create the agent assistant");
  await page.getByTestId("template-apply").click();

  await expect(target).toHaveValue("support-assistant-2");
  await expect(page.getByTestId("template-q-product")).toHaveValue("Later");
  await expect(page.getByTestId("template-apply")).toHaveText("Finish");
  await expect(page.getByTestId("template-apply")).toBeEnabled();
  await page.getByTestId("template-apply").click();
  await expect.poll(() => sent).toEqual(["support-assistant-2", "support-assistant-2"]);
});

// The same holds when the apply finished and only its answer was lost: the setup is on
// record, not as unfinished, and the next press changes it instead of making a third.
test("a setup whose answer was lost is chosen for the next try", async ({ page }) => {
  const earlier = { name: "support-assistant", version: "1.0.0", answers: { product: "Earlier" }, agents: {}, schedules: {}, appliedAt: "", createdAt: "" };
  let done = false;
  let down = false;
  await page.route("**/v1/bundles", (route) =>
    down
      ? route.fulfill({ status: 500, json: { error: "restarting" } })
      : route.fulfill({ json: { bundles: done ? [earlier, { ...earlier, name: "support-assistant-2", answers: { product: "Later" } }] : [earlier] } }),
  );
  await page.route("**/v1/bundles/apply", async (route) => {
    const body = route.request().postDataJSON() as { dryRun?: boolean };
    if (body.dryRun) return route.continue();
    done = true;
    return route.abort("connectionreset");
  });
  await page.goto("/agents/templates/support-assistant?api=http://127.0.0.1:18080");
  await waitForShell(page);
  await page.getByTestId("template-q-product").fill("Later");
  await page.getByTestId("template-harness").selectOption("demo");
  await expect(page.getByTestId("template-plan")).toContainText("Create the agent assistant");
  down = true;
  await page.getByTestId("template-apply").click();
  // The list can't be read for a while, and the person corrects an answer meanwhile. The
  // setup the try made is still chosen once the list loads, with the corrected answer.
  await expect(page.getByTestId("template-applied-error")).toBeVisible({ timeout: 20_000 });
  await page.getByTestId("template-q-product").fill("Later Ltd");
  down = false;
  await page.getByRole("button", { name: "Try again" }).click();
  await expect(page.getByTestId("template-target")).toHaveValue("support-assistant-2");
  await expect(page.getByTestId("template-q-product")).toHaveValue("Later Ltd");
  await expect(page.getByTestId("template-apply")).toHaveText("Update");
});

// The support desk is four agents. The page asks where the order system's tool server is,
// plans them all and says which keys and accounts are still missing.
test("the customer support template plans its four agents and their connections", async ({ page }) => {
  await page.goto("/agents/new?api=http://127.0.0.1:18080");
  await waitForShell(page);
  await page.getByTestId("new-agent-template-customer-support").click();
  await page.getByTestId("wizard-next").click();
  await expect(page).toHaveURL(/\/agents\/templates\/customer-support/);
  await expect(page.getByTestId("template-contents")).toContainText("front-desk");
  await page.getByTestId("template-q-company").fill("Acme");
  await expect(page.getByTestId("template-plan-waiting")).toBeVisible();
  await page.getByTestId("template-q-orders_url").fill("https://tools.example.com/mcp");
  await page.getByTestId("template-harness").selectOption("demo");
  const plan = page.getByTestId("template-plan");
  for (const agent of ["front-desk", "orders", "billing", "bug-desk"]) {
    await expect(plan).toContainText(`Create the agent ${agent}`);
  }
  await expect(plan).toContainText("Create the tool server orders");
  const needs = page.getByTestId("template-needs");
  await expect(needs).toContainText("orders-api-key");
  await expect(needs).toContainText("stripe-api-key");
  await expect(needs).toContainText("linear");
});

// A choice made after a failed try stands: when the list loads again, the page doesn't go
// back to the setup the failed try was for, with answers meant for a new one.
test("a failed update doesn't pull a later choice back to the old setup", async ({ page }) => {
  const earlier = { name: "support-assistant", version: "1.0.0", answers: { product: "Earlier" }, agents: {}, schedules: {}, appliedAt: "", createdAt: "" };
  let down = false;
  const sent: string[] = [];
  await page.route("**/v1/bundles", (route) =>
    down ? route.fulfill({ status: 500, json: { error: "restarting" } }) : route.fulfill({ json: { bundles: [earlier] } }),
  );
  await page.route("**/v1/bundles/apply", async (route) => {
    const body = route.request().postDataJSON() as { dryRun?: boolean; bundle: { name: string } };
    if (body.dryRun) return route.continue();
    sent.push(body.bundle.name);
    down = true;
    return route.fulfill({ status: 500, json: { error: "restarting" } });
  });
  await page.goto("/agents/templates/support-assistant?api=http://127.0.0.1:18080");
  await waitForShell(page);
  const target = page.getByTestId("template-target");
  await target.selectOption({ label: "Update the one for Earlier" });
  await page.getByTestId("template-harness").selectOption("demo");
  await expect(page.getByTestId("template-apply")).toHaveText("Update");
  await page.getByTestId("template-apply").click();
  await expect.poll(() => sent).toEqual(["support-assistant"]);
  await expect(page.getByTestId("template-applied-error")).toBeVisible({ timeout: 20_000 });

  // The person turns to a new setup while the list can't be read, and then it loads.
  await target.selectOption("");
  await page.getByTestId("template-q-product").fill("Brand new");
  down = false;
  await page.getByRole("button", { name: "Try again" }).click();
  await expect(page.getByTestId("template-applied-error")).toHaveCount(0);
  await expect(page.getByTestId("template-plan")).toContainText("Create the agent assistant");
  await expect(target).toHaveValue("");
  await expect(page.getByTestId("template-apply")).toHaveText("Set up");
});

// Without the list of what the workspace has applied, the page can't tell a new setup
// from one it would overwrite, so it sets up nothing.
test("a template is not set up while the applied bundles can't be read", async ({ page }) => {
  await page.route("**/v1/bundles", (route) => route.fulfill({ status: 500, json: { error: "unavailable" } }));
  await page.goto("/agents/templates/support-assistant?api=http://127.0.0.1:18080");
  await waitForShell(page);
  await page.getByTestId("template-q-product").fill("Acme");
  await expect(page.getByTestId("template-applied-error")).toBeVisible({ timeout: 20_000 });
  await expect(page.getByTestId("template-apply")).toBeDisabled();
});
