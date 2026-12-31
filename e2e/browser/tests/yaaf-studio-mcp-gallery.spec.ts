import { expect, test } from "@playwright/test";
import { waitForShell } from "./studio-helpers";

// Picking a known server fills in its address and sign-in, and says what the workspace
// still has to set up for it.
test("the wizard fills in a known tool server", async ({ page, request }) => {
  const listed = ((await (await request.get("/v1/mcp-gallery")).json()) as { servers: { key: string; url: string }[] }).servers;
  const linear = listed.find((s) => s.key === "linear")!;
  const stripe = listed.find((s) => s.key === "stripe")!;

  await page.goto("/integrations/mcp/new?api=http://127.0.0.1:18080");
  await waitForShell(page);
  await expect(page.getByTestId("wizard-next")).toBeDisabled();
  await page.getByTestId("mcp-gallery-linear").click();
  await expect(page.getByTestId("cat-mcp-name")).toHaveValue("linear");
  await expect(page.getByTestId("cat-mcp-url")).toHaveValue(linear.url);
  await expect(page.getByTestId("mcp-gallery-missing")).toContainText("no OAuth app named linear");
  await page.getByTestId("wizard-next").click();
  await expect(page.locator("#cat-mcp-workspace-provider")).toHaveValue("linear");
  await page.getByTestId("wizard-back").click();

  // Another pick replaces the first, sign-in included.
  await page.getByTestId("mcp-gallery-stripe").click();
  await expect(page.getByTestId("cat-mcp-url")).toHaveValue(stripe.url);
  await expect(page.getByTestId("mcp-gallery-missing")).toContainText("no secret named stripe-api-key");
  await page.getByTestId("wizard-next").click();
  await expect(page.locator("#cat-mcp-secret")).toHaveValue("stripe-api-key");

  // GitHub's OAuth app exists in this workspace. What is missing is the connected account.
  await page.getByTestId("wizard-back").click();
  await request.delete("/v1/connections/github");
  await page.getByTestId("mcp-gallery-github").click();
  await expect(page.getByTestId("mcp-gallery-note")).toContainText("GitHub");
  await expect(page.getByTestId("mcp-gallery-missing")).toContainText("account isn't connected");

  // A list that couldn't be read doesn't count as empty.
  await page.route("**/v1/secrets", (route) => route.fulfill({ status: 500, json: { error: "boom" } }));
  await page.reload();
  await waitForShell(page);
  await page.getByTestId("mcp-gallery-stripe").click();
  await expect(page.getByTestId("mcp-gallery-note")).toContainText("agent API key");
  await expect(page.getByTestId("mcp-gallery-missing")).toHaveCount(0);
});
