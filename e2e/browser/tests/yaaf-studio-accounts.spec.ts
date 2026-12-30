import { expect, test, type APIRequestContext } from "@playwright/test";
import { createAgent, deleteAgent, uniqueName } from "./studio-helpers";

const SHOTS = process.env.YAAF_SHOTS;

async function userOf(request: APIRequestContext, agentId: string, accountId: string, endUserId: string, prompt?: string): Promise<string> {
  const mint = await request.post("/v1/auth/end-user-token", { data: { endUserId, accountId, agentIds: [agentId], environment: "dev" } });
  expect(mint.ok()).toBeTruthy();
  const headers = { Authorization: `Bearer ${(await mint.json()).token}` };
  const thread = await (await request.post("/v1/threads", { headers, data: { agentId } })).json();
  if (prompt) {
    const sent = await request.post(`/v1/threads/${thread.id}/messages`, { headers, data: { content: prompt } });
    expect(sent.status()).toBe(202);
    const { runId } = await sent.json();
    await expect.poll(async () => (await (await request.get(`/v1/runs/${runId}`)).json()).status, { timeout: 30_000 }).not.toBe("running");
  }
  return headers.Authorization;
}

test("customer accounts: limits, usage and deletion", async ({ page, request }) => {
  const { id: agentId } = await createAgent(request, uniqueName("accounts"));
  const ann = await userOf(request, agentId, "globex", "ann@globex.example", "Where is my order?");
  await userOf(request, agentId, "globex", "bob@globex.example", "Change my address");
  await userOf(request, agentId, "initech", "ann@globex.example");

  await page.goto("/accounts");
  await expect(page.getByTestId("account-row")).toHaveCount(2);
  if (SHOTS) await page.screenshot({ animations: "disabled", path: `${SHOTS}/accounts.png` });

  // Add one by hand, before its first user.
  await page.getByTestId("add-account-btn").click();
  await page.getByTestId("account-id").fill("not/valid");
  await expect(page.getByTestId("add-account-confirm")).toBeDisabled();
  await page.getByTestId("account-id").fill("hooli");
  await page.getByTestId("account-name").fill("Hooli");
  await page.getByTestId("add-account-confirm").click();
  await expect(page).toHaveURL(/\/accounts\/hooli$/);
  await expect(page.getByRole("heading", { name: "Hooli" })).toBeVisible();

  // The workspace's default applies until an account has its own limit.
  await page.goto("/settings?tab=limits");
  await page.getByTestId("account-default-perDay").fill("50");
  if (SHOTS) await page.screenshot({ animations: "disabled", path: `${SHOTS}/default-limits.png` });
  await page.getByTestId("save-limits").click();
  await expect(page.getByTestId("toast").getByText("Limits saved")).toBeVisible();
  await page.goto("/accounts/globex");
  await expect(page.getByTestId("thread-row")).toHaveCount(2);
  if (SHOTS) await page.screenshot({ animations: "disabled", path: `${SHOTS}/account.png` });
  await page.getByTestId("account-tab-settings").click();
  await expect(page.getByTestId("account-limit-perDay")).toHaveAttribute("placeholder", "50 (default)");
  await page.getByTestId("account-name-edit").fill("Globex Corporation");
  await page.getByTestId("account-limit-perDay").fill("2.5");
  await expect(page.getByTestId("save-account")).toBeDisabled();
  await page.getByTestId("account-limit-perDay").fill("1");
  await page.getByTestId("account-limit-perMinute").fill("0");
  if (SHOTS) await page.screenshot({ animations: "disabled", path: `${SHOTS}/account-limits.png` });
  await page.getByTestId("save-account").click();
  await expect(page.getByTestId("toast").getByText("Account saved")).toBeVisible();
  const saved = await (await request.get("/v1/accounts/globex")).json();
  expect(saved.limits).toEqual({ runsPerMinute: 0, runsPerDay: 1 });
  const run = () => request.post(`/v1/agents/${agentId}/runs`, { headers: { Authorization: ann }, data: { prompt: "one more" } });
  expect((await run()).status()).toBe(202); // counted from when the limit is set
  const over = await run();
  expect(over.status()).toBe(429);
  expect((await over.json()).scope).toBe("account");

  // Delete one user, whose token stops working. The same id in another account stays.
  await page.getByTestId("delete-user-btn").click();
  await page.getByTestId("delete-user-id").fill("ann@globex.example");
  await page.getByTestId("delete-user-confirm").click();
  await expect(page.getByTestId("toast").getByText("Deleted ann@globex.example and 2 threads")).toBeVisible();
  expect((await request.get("/v1/threads", { headers: { Authorization: ann } })).status()).toBe(401);
  await page.goto("/threads?accountId=initech");
  await expect(page.getByTestId("thread-row")).toHaveCount(1);
  await page.getByTestId("account-filter").selectOption("globex");
  await expect(page.getByTestId("thread-row")).toHaveCount(1);
  await expect(page.getByTestId("thread-row")).toContainText("bob@globex.example");

  // Delete the whole account.
  await page.goto("/accounts/globex");
  await page.getByTestId("account-tab-settings").click();
  await page.getByTestId("delete-account-btn").click();
  await expect(page.getByTestId("delete-account-confirm")).toBeDisabled();
  await page.getByTestId("delete-account-id").fill("globex");
  await page.getByTestId("delete-account-confirm").click();
  await expect(page).toHaveURL(/\/accounts$/);
  await expect(page.getByTestId("account-row")).toHaveCount(2);
  await expect(page.getByTestId("account-row").filter({ hasText: "globex" })).toHaveCount(0);

  // Leave the shared server without limits for the other specs.
  await request.put("/v1/workspace", { data: { accountLimits: {} } });
  for (const id of ["initech", "hooli"]) await request.delete(`/v1/accounts/${id}`);
  await deleteAgent(request, agentId);
});

test("a tool server with a vault secret can be told who the user is", async ({ page }) => {
  await page.goto("/integrations/mcp/new");
  await page.getByTestId("cat-mcp-name").fill("crm");
  await page.getByTestId("cat-mcp-url").fill("https://mcp.example.com/mcp");
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.locator("#cat-mcp-send-identity")).toHaveCount(0);
  await page.getByTestId("cat-mcp-auth-workspace-secret").click();
  await page.locator("#cat-mcp-secret").fill("crm-key");
  await page.locator("#cat-mcp-send-identity").click();
  if (SHOTS) await page.screenshot({ animations: "disabled", path: `${SHOTS}/send-identity.png` });
  const test = page.waitForRequest((r) => r.url().includes("/v1/mcp-servers") && r.method() === "POST");
  await page.getByRole("button", { name: "Continue" }).click();
  expect((await test).postDataJSON().auth).toEqual({ type: "workspace-secret", secretRef: "crm-key", sendIdentity: true });
});
