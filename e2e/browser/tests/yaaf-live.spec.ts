import { expect, test, type Page } from "@playwright/test";

// The chat in Studio with real models. It runs only with YAAF_LIVE_TESTS=1 (see
// playwright.config.ts), and then e2e-server gives the workers the real keys.

/** Sends a message and returns the answer's element once the turn is over. */
async function ask(page: Page, turn: number, text: string, during?: () => Promise<void>) {
  await page.getByTestId("chat-input").fill(text);
  await page.getByTestId("chat-send-btn").click();
  await during?.();
  const answer = page.getByTestId("assistant-message").nth(turn - 1);
  await expect(answer).toHaveAttribute("data-state", "completed");
  return answer;
}

async function switchTo(page: Page, harness: string, model: string, version: string) {
  await page.getByTestId("harness-select").selectOption(harness);
  await page.getByTestId("model-input").fill(model);
  await page.getByTestId("save-version-btn").click();
  await page.getByTestId("publish-note").fill(`Switch to ${harness}`);
  await page.getByTestId("publish-confirm").click();
  await expect(page.getByTestId("agent-version-badge")).toHaveText(version);
}

test("a conversation in Studio with Claude, then OpenAI, then Gemini", async ({ page }) => {
  test.setTimeout(300_000);
  await page.goto("/?api=http://127.0.0.1:18080");
  await page.getByTestId("nav-agents").click();
  await page.getByTestId("agent-row").first().click();
  await expect(page.getByTestId("harness-select")).toHaveValue("claude-agent-sdk");

  await ask(page, 1, "Our secret code is TITAN-909. Reply only with OK; don't use any tools.");

  const repos = await ask(page, 2, "Please check github: which repositories do I have? List their full names.", async () => {
    const opened = page.waitForEvent("popup");
    await page.getByTestId("connect-oauth-btn").click();
    const popup = await opened;
    await popup.getByRole("button", { name: "Continue to github" }).click();
    await popup.locator("#oauth-grant-btn").click();
    await expect(page.getByTestId("oauth-connected-badge")).toBeVisible();
  });
  await expect(repos).toContainText("acme/billing-service");

  await ask(page, 3, 'Please create issue "Latency spike" on GitHub. The tool chooses the repository, so call it right away.', async () => {
    await expect(page.getByTestId("approval-card")).toContainText("github:create_issue");
    await page.getByTestId("approve-btn").click();
    await expect(page.getByTestId("approval-status")).toContainText("approved");
  });
  const trace = page.getByTestId("trace-inspector");
  await trace.getByRole("button", { name: "tool.call.result" }).last().click();
  await expect(trace).toContainText("Created GitHub issue #101");

  await switchTo(page, "openai-agents-sdk", "gpt-6-luna", "v2");
  await expect(await ask(page, 4, "What was the secret code?")).toContainText("TITAN-909");
  await expect(page.getByTestId("handoff-banner").last()).toContainText("openai-agents-sdk");

  await switchTo(page, "antigravity-sdk", "gemini-4-hydrogen", "v3");
  await expect(await ask(page, 5, "Once more: what was the secret code?")).toContainText("TITAN-909");
  await expect(page.getByTestId("handoff-banner").last()).toContainText("antigravity-sdk");
});
