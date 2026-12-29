import { expect, test, type Page } from "@playwright/test";

// The server side (sign-in, codes, tokens) is covered by control-plane/server/connected_apps_test.go.

async function askToConnect(page: Page, change: Record<string, unknown> = {}) {
  const answers: Record<string, unknown>[] = [];
  await page.route("**/v1/connected-apps/request**", async (route) => {
    if (route.request().method() === "POST") {
      answers.push(route.request().postDataJSON());
      await route.fulfill({ json: { redirectTo: "http://127.0.0.1:18080/back-in-the-app?code=x" } });
      return;
    }
    await route.fulfill({
      json: {
        name: "Test App",
        clientHost: "app.example",
        redirectHost: "app.example",
        local: false,
        permissions: ["read", "build", "publish"],
        email: "pat@acme.io",
        workspaces: [
          { id: "ws_a", name: "Alpha", role: "admin" },
          { id: "ws_b", name: "Beta", role: "viewer" },
        ],
        ...change,
      },
    });
  });
  await page.goto("/connect-app?request=signed.request");
  return answers;
}

test("allowing an app sends the chosen workspace and permissions", async ({ page }) => {
  const answers = await askToConnect(page);
  await expect(page.getByTestId("connect-app-host")).toHaveText("app.example");
  await expect(page.getByTestId("connect-app-local")).toHaveCount(0);
  await page.getByTestId("connect-app-workspace").selectOption("ws_b");
  await expect(page.getByText("As a viewer in this workspace")).toBeVisible();
  await page.getByTestId("connect-app-build").click();
  await page.getByTestId("connect-app-allow").click();
  await expect(page).toHaveURL(/back-in-the-app\?code=x/);
  expect(answers).toEqual([{ request: "signed.request", approve: true, workspaceId: "ws_b", permissions: ["read"] }]);
});

test("publishing is off until an admin turns it on", async ({ page }) => {
  const answers = await askToConnect(page);
  const publish = page.getByTestId("connect-app-publish");
  await expect(publish).toHaveAttribute("aria-checked", "false");
  await publish.click();
  // It doesn't carry over to a workspace where the person isn't an admin.
  await page.getByTestId("connect-app-workspace").selectOption("ws_b");
  await expect(publish).toBeDisabled();
  await expect(publish).toHaveAttribute("aria-checked", "false");
  await page.getByTestId("connect-app-workspace").selectOption("ws_a");
  await page.getByTestId("connect-app-allow").click();
  await expect(page).toHaveURL(/back-in-the-app/);
  expect(answers[0]).toMatchObject({ workspaceId: "ws_a", permissions: ["read", "build", "publish"] });
});

test("cancelling tells the app no, and local apps come with a warning", async ({ page }) => {
  const answers = await askToConnect(page, { local: true, redirectHost: "127.0.0.1" });
  await expect(page.getByTestId("connect-app-local")).toBeVisible();
  await page.getByTestId("connect-app-cancel").click();
  await expect(page).toHaveURL(/back-in-the-app/);
  expect(answers).toEqual([{ request: "signed.request", approve: false }]);
});

test("a refused request says what to do next", async ({ page }) => {
  await page.route("**/v1/connected-apps/request**", (route) =>
    route.fulfill({ status: 400, json: { error: "this request has expired; go back to the app and connect again" } }),
  );
  await page.goto("/connect-app?request=old.request");
  await expect(page.getByTestId("connect-app-error")).toHaveText("This request has expired; go back to the app and connect again.");
});

test("a connected app can be disconnected", async ({ page }) => {
  let apps = [
    {
      id: "app_1", tenantId: "default", clientId: "https://app.example/client.json", name: "Test App", redirectUri: "https://app.example/cb",
      permissions: ["read", "build"], email: "pat@acme.io", createdAt: new Date().toISOString(), lastUsedAt: new Date().toISOString(), expiresAt: new Date().toISOString(),
    },
  ];
  await page.route("**/v1/connected-apps**", async (route) => {
    if (route.request().method() === "DELETE") apps = [];
    await route.fulfill({ json: { apps, mcpUrl: "https://yaaf.example/mcp" } });
  });
  await page.goto("/developers?tab=apps");
  await expect(page.getByTestId("mcp-url")).toHaveValue("https://yaaf.example/mcp");
  await expect(page.getByTestId("connected-app-row")).toContainText("app.example");
  await page.getByTestId("disconnect-app").click();
  await page.getByTestId("disconnect-app-confirm").click();
  await expect(page.getByText("No connected apps")).toBeVisible();
});
