import { expect, test } from "@playwright/test";
import { createAgent, deleteAgent, getAgent, uniqueName } from "./studio-helpers";

test("Antigravity SDK harness, multi-agent delegation, and schedules UI work end to end", async ({ page, request }) => {
  const parent = await createAgent(request, uniqueName("e2e-pr4-parent"));
  const helper = await createAgent(request, uniqueName("e2e-pr4-helper"));
  try {
    // 1. Agent Build: select antigravity-sdk harness, opt in to delegating to helper, publish.
    await page.goto(`/agents/${parent.id}/build`);
    await expect(page.getByTestId("harness-select")).toBeVisible();
    await page.getByTestId("harness-select").selectOption("antigravity-sdk");
    await expect(page.getByTestId("model-input")).toHaveValue("gemini-4-neon");
    const chosenModel = "gemini-4-neon";

    const delegation = page.getByTestId("delegation-section");
    await expect(delegation).toBeVisible();
    await page.getByTestId(`delegate-agent-toggle-${helper.id}`).click();

    await page.getByTestId("draft-bar-publish").click();
    await expect(page.getByTestId("publish-dialog")).toBeVisible();
    await page.getByTestId("publish-confirm").click();
    await expect(page.getByTestId("publish-dialog")).toBeHidden();

    // Confirm persisted spec on the server.
    const updated = await getAgent(request, parent.id);
    const latest = updated.versions[String(updated.latestVersion)];
    expect(latest.runtime.harness).toBe("antigravity-sdk");
    expect(latest.runtime.model).toBe(chosenModel);
    expect(latest.tools?.builtIn?.delegateAgents).toContain(helper.id);

    // The helper was never promoted, so Studio says that this agent can't call it in prod.
    const notice = page.getByTestId("unavailable-helpers");
    await expect(page.getByTestId(`delegate-agent-toggle-${helper.id}`)).toContainText("not in prod");
    await page.goto(`/agents/${parent.id}/deploy`);
    await expect(page.getByTestId("env-card-prod")).toBeVisible();
    await expect(notice).toHaveCount(0); // nothing is in prod yet
    await page.getByTestId("promote-prod-btn").click();
    await expect(page.getByTestId("promote-dialog").getByTestId("unavailable-helpers")).toContainText(`${helper.versions["1"].metadata.name} isn't in prod`);
    await page.getByTestId("promote-note").fill("Ship it anyway");
    await page.getByTestId("promote-confirm-input").fill("prod");
    await page.getByTestId("promote-confirm").click();
    await expect(page.getByTestId("env-card-prod").getByTestId("unavailable-helpers")).toBeVisible();
    await page.goto("/environments");
    await expect(page.getByTestId(`helpers-missing-${parent.id}`)).toHaveText("1 helper unavailable");
    const promoted = await request.post(`/v1/agents/${helper.id}/promote`, { data: { environment: "prod", version: 1 } });
    expect(promoted.ok()).toBeTruthy();
    await page.reload();
    await expect(page.getByTestId("environments-table")).toBeVisible();
    await expect(page.getByTestId(`helpers-missing-${parent.id}`)).toHaveCount(0);

    // 2. Agent Deploy: create a recurring cron schedule, verify it renders, then delete it.
    await page.goto(`/agents/${parent.id}/deploy`);
    const schedSection = page.getByTestId("schedules-section");
    await expect(schedSection).toBeVisible();

    await page.getByTestId("new-schedule-btn").click();
    await expect(page.getByTestId("new-schedule-dialog")).toBeVisible();
    await page.getByTestId("schedule-name-input").fill("Hourly status digest");
    await page.getByTestId("schedule-cron-input").fill("0 * * * *");
    await page.getByTestId("schedule-prompt-input").fill("Summarize current cluster health.");
    await page.getByTestId("save-schedule-btn").click();
    await expect(page.getByTestId("new-schedule-dialog")).toBeHidden();

    await expect(schedSection).toContainText("Hourly status digest");
    await expect(schedSection).toContainText("0 * * * *");

    // Delete the schedule and verify it is removed.
    await schedSection.locator("[data-testid^='delete-schedule-']").first().click();
    await expect(schedSection).not.toContainText("Hourly status digest");
  } finally {
    await deleteAgent(request, parent.id);
    await deleteAgent(request, helper.id);
  }
});

test("OAuth starter templates, floating widget embed snippet, vault key rotation, and channel security controls", async ({
  page,
  request,
}) => {
  // 1. Starter OAuth templates auto-fill the registration dialog.
  await page.goto("/integrations?tab=oauth");
  await page.getByTestId("add-oauth-provider-btn").click();
  await expect(page.getByTestId("oauth-starter-templates")).toBeVisible();
  await page.getByTestId("oauth-template-github").click();
  await expect(page.locator("#oauth-auth-url")).toHaveValue("https://github.com/login/oauth/authorize");
  await expect(page.locator("#oauth-token-url")).toHaveValue("https://github.com/login/oauth/access_token");
  await expect(page.getByTestId("oauth-callback-url")).toContainText("/v1/oauth/callback");
  await expect(page.locator("#oauth-basic")).not.toBeChecked();

  // Notion takes the client secret in a header. Register it, then remove it.
  await page.getByTestId("oauth-template-notion").click();
  await expect(page.locator("#oauth-basic")).toBeChecked();
  await page.locator("#oauth-cid").fill("notion-client");
  await page.locator("#oauth-secret").fill("notion-secret");
  await page.getByRole("button", { name: "Register", exact: true }).click();
  await expect(page.getByTestId("oauth-providers")).toContainText("client notion-client");
  await page.getByRole("button", { name: "Delete notion" }).click();
  await expect(page.getByTestId("oauth-providers")).not.toContainText("client notion-client");

  // 2. Developers -> Embed shows the floating widget <script> snippet and /yaaf-widget.js is served.
  await page.goto("/developers?tab=embed");
  const widgetSnippet = page.getByTestId("embed-widget-snippet");
  await expect(widgetSnippet).toBeVisible();
  await expect(widgetSnippet).toContainText("/yaaf-widget.js");
  await expect(widgetSnippet).toContainText('data-yaaf-auto="true"');

  const widgetRes = await request.get("/yaaf-widget.js");
  expect(widgetRes.ok()).toBeTruthy();
  const widgetBody = await widgetRes.text();
  expect(widgetBody).toContain("YaafWidget");

  // 3. Settings -> Operator admin Vault Key Rotation rotates from v1 to v2.
  await page.goto("/settings");
  await expect(page.getByTestId("vault-rotate-card")).toBeVisible();
  await page.getByTestId("vault-key-version-input").fill("v2");
  await page.getByTestId("vault-rotate-btn").click();
  await expect(page.getByTestId("vault-rotate-result")).toContainText("Rotated to v2");

  // 4. Channels -> Slack Socket Mode toggle reveals App-level token input.
  await page.goto("/channels/slack/setup");
  await page.getByTestId("wizard-next").click();
  await page.getByTestId("wizard-next").click();
  await expect(page.locator("#slack-socket-mode")).toBeVisible();
  await expect(page.getByTestId("slack-app-token-input")).toHaveCount(0);
  await page.locator("#slack-socket-mode").click();
  await expect(page.getByTestId("slack-app-token-input")).toBeVisible();

  // 5. Channels -> Teams RS256 JWKS verification switch and OpenID metadata URL input render.
  await page.goto("/channels/teams/setup");
  await page.getByTestId("wizard-next").click();
  await page.getByTestId("wizard-next").click();
  await expect(page.locator("#teams-rs256")).toBeVisible();
  await expect(page.getByTestId("teams-openid-url-input")).toBeVisible();
});
