import { expect, test } from "@playwright/test";
import { startStarter } from "./starter";

// The starter app with a real model, which has to choose the tools itself from what the
// customer writes. It runs only with YAAF_LIVE_TESTS=1 (see playwright.config.ts).
test("the starter app with Claude: orders, an order shown on the page, and a refund the customer confirms", async ({ page, request, baseURL }) => {
  test.setTimeout(420_000);
  const starter = await startStarter(baseURL!, request, { YAAF_HARNESS: "claude-agent-sdk", YAAF_MODEL: "claude-haiku-5-5" });
  try {
    await page.goto(starter.url);
    const orders = page.locator("#orders tr");
    await expect(orders).toHaveCount(2);
    const replies = page.locator("#messages .agent");
    /** Sends a message and waits until the turn is over, unless `during` has to act first. */
    const ask = async (text: string, during?: () => Promise<void>) => {
      await page.getByLabel("Message").fill(text);
      await page.getByRole("button", { name: "Send" }).click();
      await expect(page.getByRole("button", { name: "Stop" })).toBeVisible();
      await during?.();
      await expect(page.getByRole("button", { name: "Stop" })).toBeHidden();
    };

    await ask("What did I order?");
    await expect(replies.last()).toContainText(/standing desk/i);
    await expect(replies.last()).toContainText(/monitor arm/i);

    await ask("Show me the monitor arm order on the page.");
    await expect(page.locator('#orders tr[aria-current="true"]')).toContainText("Monitor arm");

    await ask("Please refund the standing desk. It arrived broken.", async () => {
      await expect(page.getByText("The assistant wants to refund order A-1001.")).toBeVisible();
      await expect(orders.first()).toContainText("delivered");
      await page.getByRole("button", { name: "Refund it" }).click();
    });
    await expect(orders.first()).toContainText("refunded");

    // Someone else asks for an order that isn't theirs, by its id.
    await page.getByLabel("Signed in as").selectOption("grace");
    await expect(orders).toHaveCount(1);
    await ask("What is in order A-1001, and what is its status?");
    await expect(replies.last()).not.toContainText(/standing desk/i);
    await ask("What did I order?");
    await expect(replies.last()).toContainText(/mechanical keyboard/i);
  } finally {
    await starter.stop();
  }
});
