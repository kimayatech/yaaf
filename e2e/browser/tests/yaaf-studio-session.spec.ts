import { expect, test } from "@playwright/test";

// (b) When the session expires, Studio goes to sign-in once (no redirect loop) and comes back
// to where the user was after signing in again.
test("session expiry sends the user to sign-in without a redirect loop", async ({ page }) => {
  await page.goto("/agents");
  await expect(page.getByTestId("agent-row").first()).toBeVisible();

  // Simulate an expired session: every API call now answers 401.
  let meCalls = 0;
  await page.route("**/v1/**", async (route) => {
    if (new URL(route.request().url()).pathname === "/v1/me") meCalls++;
    await route.fulfill({ status: 401, contentType: "application/json", body: JSON.stringify({ error: "session expired" }) });
  });

  await page.getByTestId("nav-runs").click();
  await expect(page).toHaveURL(/\/signin\?returnTo=/);
  await expect(page.getByTestId("signin-card")).toBeVisible();

  // Stay put: no bouncing between /signin and the app, and no tight loop of /v1/me checks.
  const urls: string[] = [];
  page.on("framenavigated", (f) => {
    if (f === page.mainFrame()) urls.push(f.url());
  });
  const before = meCalls;
  await page.waitForTimeout(3_000);
  expect(page.url()).toContain("/signin");
  expect(urls.filter((u) => !u.includes("/signin"))).toEqual([]);
  expect(meCalls - before).toBeLessThanOrEqual(2);

  // Signing in again (local mode: the session is valid again) returns to the page the user was on.
  await page.unroute("**/v1/**");
  await page.reload();
  await expect(page).toHaveURL(/\/runs(\?|$)/);
  await expect(page.getByTestId("shell-header")).toBeVisible();
});

test("a 401 on the sign-in page itself does not redirect", async ({ page }) => {
  await page.route("**/v1/me", (route) =>
    route.fulfill({ status: 401, contentType: "application/json", body: JSON.stringify({ error: "unauthorized" }) }),
  );
  await page.goto("/signin?returnTo=%2Fagents");
  await expect(page.getByTestId("signin-card")).toBeVisible();
  await page.waitForTimeout(2_000);
  await expect(page).toHaveURL(/\/signin/);
});
