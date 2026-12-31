import { expect, test, type Page } from "@playwright/test";

/** Opens the publish dialog, adds a release note and publishes a new immutable version. */
async function publish(page: Page, note: string) {
  await page.getByTestId("save-version-btn").click();
  await page.getByTestId("publish-note").fill(note);
  await page.getByTestId("publish-confirm").click();
  await expect(page.getByTestId("publish-dialog")).toHaveCount(0);
}

test("full end-to-end Studio + Chat UI: streaming, Connect OAuth popup, HITL approval, and mid-thread harness switching (Claude -> OpenAI -> Pi)", async ({
  page,
}) => {
  test.setTimeout(120_000);
  await page.goto("/?api=http://127.0.0.1:18080");

  // 0. Console shell: Home loads, sidebar navigation opens the Agents list and the agent workspace.
  await expect(page.getByTestId("stat-agents")).toBeVisible();
  await page.getByTestId("nav-agents").click();
  await page.getByTestId("agent-row").first().click();
  await expect(page).toHaveURL(/\/agents\/[^/]+\/build$/);

  // 1. Verify Studio loaded the pre-seeded portable agent and embedded @yaaf-ai/react chat.
  await expect(page.getByTestId("agent-version-badge")).toHaveText("v1");
  await expect(page.getByTestId("harness-select")).toHaveValue("claude-agent-sdk");
  await expect(page.getByTestId("yaaf-chat")).toBeVisible();

  const chatInput = page.getByTestId("chat-input");
  const sendBtn = page.getByTestId("chat-send-btn");

  // 2. Turn 1 on Claude Agent SDK: establish a secret code and verify streamed response + trace inspector.
  await chatInput.fill("Remember secret code: TITAN-909");
  await sendBtn.click();

  const firstAssistant = page.getByTestId("assistant-message").nth(0);
  await expect(firstAssistant).toContainText("[claude-harness]");
  await expect(firstAssistant).toContainText("TITAN-909");
  await expect(page.getByTestId("trace-inspector")).toContainText("run.completed");

  // 3. Turn 2: End-User Connect Auth OAuth flow inside live chat popup.
  await chatInput.fill("Please check github repos");
  await sendBtn.click();

  // Wait for inline Connect Auth card and click Connect github -> opens real OAuth consent popup.
  const authCard = page.getByTestId("auth-card");
  await expect(authCard).toBeVisible();

  const popupPromise = page.waitForEvent("popup");
  await page.getByTestId("connect-oauth-btn").click();
  const popup = await popupPromise;
  await popup.waitForLoadState("domcontentloaded");
  // yaaf's own page asks first.
  await expect(popup.locator("h1")).toContainText("Connect your github account?");
  await popup.getByRole("button", { name: "Continue to github" }).click();
  await expect(popup.locator("h1")).toContainText("Authorize GitHub");
  await popup.locator("#oauth-grant-btn").click();

  // Verify OAuth connected badge appears and agent automatically resumes with real MCP tool result!
  await expect(page.getByTestId("oauth-connected-badge")).toBeVisible();
  const secondAssistant = page.getByTestId("assistant-message").nth(1);
  await expect(secondAssistant).toContainText("yaaf-dev/yaaf");

  // 4. Turn 3: Human-in-the-Loop (HITL) Tool Approval card -> click Approve -> completes.
  await chatInput.fill("Please create issue");
  await sendBtn.click();

  const approvalCard = page.getByTestId("approval-card");
  await expect(approvalCard).toBeVisible();
  await expect(approvalCard).toContainText("github:create_issue");
  await page.getByTestId("approve-btn").click();

  await expect(page.getByTestId("approval-status")).toContainText("approved");
  const thirdAssistant = page.getByTestId("assistant-message").nth(2);
  await expect(thirdAssistant).toContainText("Created GitHub issue #101");

  // 5. Hot-swap Harness & Model in Studio UI mid-conversation: Claude -> OpenAI Agents SDK!
  await page.getByTestId("harness-select").selectOption("openai-agents-sdk");
  await expect(page.getByTestId("model-input")).toHaveValue("gpt-6.2-sol");
  await publish(page, "Switch to OpenAI Agents SDK");
  await expect(page.getByTestId("agent-version-badge")).toHaveText("v2");

  // Send follow-up on the SAME thread and verify Portable Handoff Banner + OpenAI harness recalls TITAN-909!
  await chatInput.fill("What was the secret code?");
  await sendBtn.click();

  await expect(page.getByTestId("handoff-banner").nth(0)).toContainText("claude-agent-sdk");
  await expect(page.getByTestId("handoff-banner").nth(0)).toContainText("openai-agents-sdk");
  const fourthAssistant = page.getByTestId("assistant-message").nth(3);
  await expect(fourthAssistant).toContainText("[openai-harness]");
  await expect(fourthAssistant).toContainText("TITAN-909");

  // 6. Hot-swap again in Studio UI: OpenAI Agents SDK -> Pi (OSS Models Harness)!
  await page.getByTestId("harness-select").selectOption("pi");
  await expect(page.getByTestId("model-input")).toHaveValue("qwen2.5-coder:32b");
  await publish(page, "Switch to Pi");
  await expect(page.getByTestId("agent-version-badge")).toHaveText("v3");

  await chatInput.fill("Repeat the code from earlier");
  await sendBtn.click();

  await expect(page.getByTestId("handoff-banner").nth(1)).toContainText("openai-agents-sdk");
  await expect(page.getByTestId("handoff-banner").nth(1)).toContainText("pi");
  const fifthAssistant = page.getByTestId("assistant-message").nth(4);
  await expect(fifthAssistant).toContainText("[pi-oss-harness]");
  await expect(fifthAssistant).toContainText("TITAN-909");

  // 7. Promote v3 to prod from the Deploy tab (with a diff + note), verify env badge and history.
  await page.getByTestId("agent-tab-deploy").click();
  await page.getByTestId("promote-prod-btn").click();
  // New agents are created on dev only, so this is the first production deploy.
  await expect(page.getByTestId("promote-dialog")).toContainText("Nothing is deployed there yet");
  // Production needs a release note and the agent name typed to confirm.
  await page.getByTestId("promote-note").fill("Ship Pi harness to prod");
  await page.getByTestId("promote-confirm-input").fill("ops-copilot");
  await page.getByTestId("promote-confirm").click();
  await expect(page.getByTestId("env-badges").first()).toContainText("prod: v3");
  await expect(page.getByTestId("env-card-prod")).toContainText("v3");
  await page.getByTestId("agent-tab-build").click();

  // 8. Save memory via chat on Pi harness and verify it appears live in Studio's Memory Inspector!
  await chatInput.fill("Please save memory now");
  await sendBtn.click();
  const sixthAssistant = page.getByTestId("assistant-message").nth(5);
  await expect(sixthAssistant).toContainText("cobalt blue");

  await page.getByTestId("tab-memory").click();
  await expect(page.getByTestId("memory-inspector")).toContainText("favorite_color");
  await expect(page.getByTestId("memory-inspector")).toContainText("cobalt blue");

  // 9. Verify expandable Tool Call card shows Arguments preview + Usage metrics footer renders.
  await page.getByTestId("tool-card-toggle").first().click();
  await expect(page.getByTestId("tool-args-preview").first()).toBeVisible();
  await expect(page.getByTestId("usage-metrics-badge").first()).toContainText("tokens");
  await expect(page.getByTestId("turn-harness-badge").first()).toContainText("claude-agent-sdk / ");
  await expect(page.getByTestId("composer-hint")).toContainText("Live");

  // 10. Verify Light (default) / Dark theme toggle updates the document theme and persists across reloads.
  await expect(page.locator("html")).toHaveAttribute("data-yaaf-theme", "light");
  await page.getByTestId("user-menu").click();
  await page.getByTestId("theme-dark").click();
  await expect(page.locator("html")).toHaveAttribute("data-yaaf-theme", "dark");
  expect(await page.evaluate(() => localStorage.getItem("yaaf.theme"))).toBe("dark");
  await page.getByTestId("user-menu").click();
  await page.getByTestId("theme-light").click();
  await expect(page.locator("html")).toHaveAttribute("data-yaaf-theme", "light");

  // 11. Versions tab (history + diff), Fleet and Audit pages.
  await page.getByTestId("agent-tab-versions").click();
  await expect(page.getByTestId("version-row")).toHaveCount(3);
  await expect(page.getByTestId("diff-view")).toContainText("openai-agents-sdk");
  await page.getByTestId("nav-fleet").click();
  await expect(page.getByTestId("fleet-panel")).toContainText("local");
  await expect(page.getByTestId("fleet-panel")).toContainText("online");
  await page.getByTestId("nav-audit").click();
  await expect(page.getByTestId("audit-panel")).toContainText("agent.version_published");
  await expect(page.getByTestId("audit-panel")).toContainText("agent.promoted");
  await page.getByTestId("nav-agents").click();
  await page.getByTestId("agent-row").first().click();
  await expect(page.getByTestId("assistant-message").nth(5)).toContainText("cobalt blue");

  // 11b. Hot-swap to Python google-adk worker (v4) in Studio UI and verify Portable Handoff recall!
  await page.getByTestId("harness-select").selectOption("google-adk");
  await expect(page.getByTestId("model-input")).toHaveValue("gemini-3.8-flash");
  await publish(page, "Python ADK");
  await expect(page.getByTestId("agent-version-badge")).toHaveText("v4");

  await chatInput.fill("Repeat the code for Python ADK");
  await sendBtn.click();
  const seventhAssistant = page.getByTestId("assistant-message").nth(6);
  await expect(seventhAssistant).toContainText("[google-adk-python]");
  await expect(seventhAssistant).toContainText("TITAN-909");

  // 12. Test tab: side-by-side Compare mode broadcasts to Claude, OpenAI, and Pi simultaneously!
  await page.getByTestId("agent-tab-test").click();
  await page.getByTestId("compare-mode-toggle").click();
  await page.getByTestId("compare-broadcast-input").fill("Compare benchmark ping");
  await page.getByTestId("compare-broadcast-btn").click();
  await expect(page.getByText("[claude-harness] Acknowledged: Compare benchmark ping")).toBeVisible();
  await expect(page.getByText("[openai-harness] Acknowledged: Compare benchmark ping")).toBeVisible();
  await expect(page.getByText("[pi-oss-harness] Acknowledged: Compare benchmark ping")).toBeVisible();
});

test("console navigation: command palette, new agent, members and API keys", async ({ page }) => {
  await page.goto("/?api=http://127.0.0.1:18080");
  await expect(page.getByTestId("stat-agents")).toBeVisible();

  // Command palette navigates to pages.
  await page.keyboard.press("Control+k");
  await expect(page.getByTestId("command-palette")).toBeVisible();
  await page.getByTestId("command-input").fill("Usage");
  await page.keyboard.press("Enter");
  await expect(page).toHaveURL(/\/usage$/);
  await expect(page.getByRole("heading", { name: "Usage & cost" })).toBeVisible();

  // Keyboard chord g then a opens Agents.
  await page.locator("body").press("g");
  await page.locator("body").press("a");
  await expect(page).toHaveURL(/\/agents$/);

  // Create an agent from a template; it opens in Build with v1.
  await page.getByTestId("new-agent-btn").click();
  await expect(page).toHaveURL(/\/agents\/new$/);
  await page.getByTestId("new-agent-template-support").click();
  await page.getByTestId("wizard-next").click();
  await page.getByTestId("new-agent-name").fill("e2e-support-bot");
  // With a name set, the remaining steps are optional: jump to Review.
  await page.getByTestId("wizard-step-review").click();
  await expect(page.getByTestId("new-agent-review")).toContainText("Support assistant");
  await page.getByTestId("create-agent-confirm").click();
  await expect(page).toHaveURL(/\/agents\/[^/]+\/build$/);
  await expect(page.getByTestId("agent-version-badge")).toHaveText("v1");
  await expect(page.getByTestId("spec-name-input")).toHaveValue("e2e-support-bot");

  // Editing the draft shows the unsaved indicator; discard resets it.
  await page.getByTestId("spec-desc-input").fill("Changed");
  await expect(page.getByTestId("draft-indicator")).toBeVisible();
  await page.getByTestId("discard-draft-btn").click();
  await expect(page.getByTestId("draft-indicator")).toHaveCount(0);

  // Invite a member and change their role.
  await page.getByTestId("nav-members").click();
  await page.getByTestId("invite-member-btn").click();
  await page.getByTestId("invite-email").fill("dana@example.com");
  await page.getByTestId("invite-confirm").click();
  const row = page.getByTestId("member-row").filter({ hasText: "dana@example.com" });
  await expect(row).toContainText("Invited");
  await row.getByTestId("member-role-select").selectOption("viewer");
  await expect(page.getByTestId("toast").last()).toContainText("Viewer");

  // Create an API key: the secret is shown once, then only its prefix is listed.
  await page.getByTestId("nav-developers").click();
  await page.getByTestId("developers-tab-keys").click();
  await page.getByTestId("create-api-key-btn").click();
  await page.getByTestId("api-key-name").fill("ci-pipeline");
  await page.getByTestId("create-api-key-confirm").click();
  await expect(page.getByTestId("api-key-secret")).toHaveValue(/^yaaf_sk_/);
  await page.keyboard.press("Escape");
  await expect(page.getByTestId("api-key-row").filter({ hasText: "ci-pipeline" })).toBeVisible();
});
