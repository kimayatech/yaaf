import { expect, test, type Page } from "@playwright/test";

/** Makes Studio see the signed-in user as a viewer (the API itself still runs as local admin). */
async function actAsViewer(page: Page) {
  await page.route("**/v1/me", async (route) => {
    const res = await route.fetch();
    const me = await res.json();
    me.principal = { ...me.principal, role: "viewer" };
    await route.fulfill({ response: res, json: me });
  });
}

test("limits: non-numbers are refused and saving leaves data retention alone", async ({ page, request }) => {
  const before = await (await request.get("/v1/workspace")).json();
  const original = before.retentionDays as number;
  // A retention that isn't the default, so a reset to 0 or 30 would show.
  const put = await request.put("/v1/workspace", { data: { retentionDays: 21 } });
  expect(put.ok(), await put.text()).toBeTruthy();
  try {
    await page.goto("/settings?tab=limits");
    const perMinute = page.getByTestId("limit-per-minute");
    const save = page.getByTestId("save-limits");
    for (const bad of ["Infinity", "1.5", "-2", "ten"]) {
      await perMinute.fill(bad);
      await expect(save).toBeDisabled();
      await expect(page.getByText("Enter a whole number of 0 or more.")).toBeVisible();
    }
    await page.getByTestId("monthly-budget").fill("1e400");
    await perMinute.fill("40");
    await expect(save).toBeDisabled();
    await page.getByTestId("monthly-budget").fill("");
    await save.click();
    await expect(page.getByTestId("toast").last()).toContainText("Limits saved");
    const after = await (await request.get("/v1/workspace")).json();
    expect(after.endUserLimits?.runsPerMinute).toBe(40);
    expect(after.retentionDays).toBe(21);

    // A refetch on window focus takes in changes made elsewhere, but keeps
    // what is being typed.
    await perMinute.fill("55");
    const other = await request.put("/v1/workspace", { data: { endUserLimits: { runsPerMinute: 40, runsPerDay: 7 }, retentionDays: 21 } });
    expect(other.ok(), await other.text()).toBeTruthy();
    await page.waitForTimeout(10_500); // past Studio's staleTime
    await page.evaluate(() => window.dispatchEvent(new Event("visibilitychange")));
    await expect(page.getByTestId("limit-per-day")).toHaveValue("7");
    await expect(perMinute).toHaveValue("55");
  } finally {
    // Leave no limit behind for other specs, and restore retention.
    const res = await request.put("/v1/workspace", {
      data: { endUserLimits: { runsPerMinute: 0, runsPerDay: 0 }, monthlyBudgetUsd: 0, retentionDays: original },
    });
    expect(res.ok(), await res.text()).toBeTruthy();
  }
});

test("old settings links redirect without trapping the Back button", async ({ page }) => {
  await page.goto("/agents");
  await expect(page.getByTestId("agent-row").first()).toBeVisible();
  await page.goto("/settings?tab=keys");
  await expect(page).toHaveURL(/\/developers\?tab=keys/);
  await page.goBack();
  await expect(page).toHaveURL(/\/agents$/);
});

test("eval cases: max seconds must be a positive number", async ({ page }) => {
  await page.goto("/evals/new?agentId=agt_ops_copilot");
  await page.getByTestId("eval-case-input").fill("hello");
  const max = page.getByTestId("eval-case-max-seconds");
  for (const bad of ["5s", "-1", "0", "Infinity"]) {
    await max.fill(bad);
    await expect(page.getByText("Enter a number of seconds above 0, such as 1.5.")).toBeVisible();
    await expect(page.getByTestId("wizard-next")).toBeDisabled();
  }
  await max.fill("1.15");
  await expect(page.getByTestId("wizard-next")).toBeEnabled();

  // JSON mode wants whole milliseconds.
  await page.getByText("Paste JSON", { exact: true }).click();
  await page.getByTestId("eval-json").fill('{"cases":[{"input":"x","expect":{"maxLatencyMs":1.5}}]}');
  await expect(page.getByText('Case 1: "maxLatencyMs" must be a whole number of milliseconds, 0 or more.')).toBeVisible();
  await expect(page.getByTestId("wizard-next")).toBeDisabled();
  await page.getByTestId("eval-json").fill('{"cases":[{"input":"x","expect":{"maxLatencyMs":1500}}]}');
  await expect(page.getByTestId("wizard-next")).toBeEnabled();
});

test("viewers: secrets tab explains access, and role-gated links look and act disabled", async ({ page }) => {
  await actAsViewer(page);
  const secretRequests: string[] = [];
  page.on("request", (r) => {
    if (new URL(r.url()).pathname === "/v1/secrets") secretRequests.push(r.url());
  });

  await page.goto("/integrations?tab=secrets");
  await expect(page.getByTestId("secrets-permission-state")).toBeVisible();

  await page.goto("/integrations/mcp/new");
  await expect(page.getByTestId("wizard-denied")).toBeVisible();
  expect(secretRequests).toEqual([]);

  await page.goto("/evals");
  const newEval = page.getByTestId("new-eval-btn");
  await expect(newEval).toHaveAttribute("aria-disabled", "true");
  await expect(newEval).toHaveCSS("opacity", "0.5");
  await newEval.dispatchEvent("click");
  await page.waitForTimeout(300);
  await expect(page).toHaveURL(/\/evals$/);
});
