import { createHmac } from "node:crypto";
import { expect, test, type APIRequestContext } from "@playwright/test";
import { createAgent, deleteAgent, uniqueName } from "./studio-helpers";

/** Sends an event the way another service would, signed as in Standard Webhooks. */
async function send(request: APIRequestContext, url: string, secret: string, id: string, event: unknown) {
  const body = JSON.stringify(event);
  const at = String(Math.floor(Date.now() / 1000));
  const signature = createHmac("sha256", Buffer.from(secret.replace("whsec_", ""), "base64")).update(`${id}.${at}.${body}`).digest("base64");
  const headers = { "content-type": "application/json", "webhook-id": id, "webhook-timestamp": at, "webhook-signature": `v1,${signature}` };
  return request.post(url, { headers, data: body });
}

test("a trigger starts the agent on a signed event", async ({ page, request }) => {
  const agent = await createAgent(request, uniqueName("e2e-trigger"));
  try {
    await page.goto(`/agents/${agent.id}/deploy`);
    const section = page.getByTestId("triggers-section");
    await expect(section).toContainText("No triggers yet");
    await page.getByTestId("new-trigger-btn").click();
    const dialog = page.getByTestId("trigger-dialog");
    await dialog.getByLabel("Name").fill("New tickets");
    await dialog.getByLabel("Prompt").fill("Answer ticket {{ticket.id}}.");
    await dialog.getByLabel("Only when").fill("ticket.priority");
    await expect(dialog).toContainText("as field = value");
    await expect(page.getByTestId("save-trigger-btn")).toBeDisabled();
    await dialog.getByLabel("Only when").fill('ticket.priority = high, "needs care, now"');
    await dialog.getByLabel("Environment").selectOption("dev");
    await page.getByTestId("save-trigger-btn").click();

    const secrets = page.getByTestId("trigger-secret-dialog");
    const url = await secrets.getByLabel("Address", { exact: true }).inputValue();
    const secret = await secrets.getByLabel("Secret", { exact: true }).inputValue();
    expect(secret).toMatch(/^whsec_/);
    await secrets.getByRole("button", { name: "Done" }).click();
    await expect(section).toContainText("No events yet.");
    await expect(page.locator("body")).not.toContainText(secret);

    // Trying an event out starts nothing.
    await section.getByRole("button", { name: "Try an event on New tickets" }).click();
    const tryOut = page.getByTestId("trigger-test-dialog");
    await tryOut.getByLabel("Event").fill("{");
    await tryOut.getByRole("button", { name: "Try it" }).click();
    await expect(tryOut).toContainText("This isn't valid JSON.");
    await tryOut.getByLabel("Event").fill('{"ticket":{"id":7,"priority":"low"}}');
    await tryOut.getByRole("button", { name: "Try it" }).click();
    await expect(page.getByTestId("trigger-test-result")).toContainText("ticket.priority has another value");
    await tryOut.getByLabel("Event").fill('{"ticket":{"id":7,"priority":"high"}}');
    await tryOut.getByRole("button", { name: "Try it" }).click();
    await expect(page.getByTestId("trigger-test-result")).toContainText("Answer ticket 7.");
    await tryOut.getByRole("button", { name: "Close" }).last().click();

    expect((await send(request, url, secret, "msg_1", { ticket: { id: 7, priority: "high" } })).status()).toBe(202);
    expect((await send(request, url, secret, "msg_1", { ticket: { id: 7, priority: "high" } })).status()).toBe(200);
    await page.reload();
    await expect(section).toContainText("came before, so it started nothing");
    await expect(page.getByTestId("schedules-section")).toContainText("Answer ticket 7.");

    // Editing keeps the secret, and pausing stops the runs.
    await section.getByRole("button", { name: "Edit trigger New tickets" }).click();
    await expect(dialog.getByLabel("Only when")).toHaveValue('ticket.priority = high, "needs care, now"');
    await dialog.getByLabel("Name").fill("Tickets");
    await page.getByTestId("save-trigger-btn").click();
    await expect(dialog).toBeHidden();
    const { triggers } = await (await request.get(`/v1/triggers?agentId=${agent.id}`)).json();
    expect(triggers[0].conditions).toEqual([{ field: "ticket.priority", values: ["high", "needs care, now"] }]);
    await section.getByRole("switch", { name: "Toggle trigger Tickets" }).click();
    await expect(section).toContainText("Paused");
    expect(await (await send(request, url, secret, "msg_2", { ticket: { id: 8, priority: "high" } })).json()).toMatchObject({ status: "ignored" });

    await section.getByRole("button", { name: "New secret for Tickets" }).click();
    await page.getByRole("button", { name: "Make a new secret" }).click();
    await expect(secrets.getByLabel("Secret", { exact: true })).not.toHaveValue(secret);
    await secrets.getByRole("button", { name: "Done" }).click();
    expect((await send(request, url, secret, "msg_3", {})).status()).toBe(401);

    await section.getByRole("button", { name: "Delete trigger Tickets" }).click();
    await page.getByRole("dialog").getByRole("button", { name: "Delete" }).click();
    await expect(section).toContainText("No triggers yet");
  } finally {
    await deleteAgent(request, agent.id);
  }
});

// GitHub itself is played by the page's routes. The server's side has tests in Go.
test("a trigger for GitHub's events", async ({ page, request }) => {
  const agent = await createAgent(request, uniqueName("e2e-github-trigger"));
  const access = {
    id: "git_1",
    kind: "github_app",
    repositories: ["github.com/acme/*"],
    push: ["yaaf/*"],
    pullRequests: true,
    appId: "42",
    tenantId: "default",
    createdAt: "2026-01-01T00:00:00Z",
    updatedAt: "2026-01-01T00:00:00Z",
  };
  const app = { on: false, otherUrl: "https://ci.example.com/hook", app: "acme-agents", appUrl: "https://github.com/apps/acme-agents", events: ["issues"] };
  let saved: Record<string, unknown> | undefined;
  await page.route("**/v1/git-access", (r) => r.fulfill({ json: { gitAccess: [access] } }));
  await page.route("**/v1/git-access/git_1/events", async (r) => {
    if (r.request().method() === "POST") {
      expect(r.request().postDataJSON()).toEqual({ replace: true });
      Object.assign(app, { on: true, otherUrl: undefined });
    }
    await r.fulfill({ json: app });
  });
  await page.route("**/v1/triggers*", async (r) => {
    if (r.request().method() === "POST") saved = r.request().postDataJSON();
    const trigger = saved && { ...saved, id: "trg_1", enabled: true, endUserId: "trigger:trg_1", createdAt: "2026-01-01T00:00:00Z", updatedAt: "2026-01-01T00:00:00Z" };
    await r.fulfill({ json: r.request().method() === "POST" ? trigger : { triggers: trigger ? [trigger] : [] } });
  });
  try {
    await page.goto("/integrations?tab=git");
    await page.getByTestId("git-access-events").click();
    const events = page.getByTestId("git-events-dialog");
    await expect(events).toContainText("https://ci.example.com/hook");
    await events.getByRole("button", { name: "Replace the address" }).click();
    await expect(events).toContainText("acme-agents sends its events here.");
    await expect(events).toContainText("Ticked on GitHub: issues.");
    if (process.env.YAAF_SHOTS) await page.screenshot({ animations: "disabled", path: `${process.env.YAAF_SHOTS}/git-events.png` });

    await page.goto(`/agents/${agent.id}/deploy`);
    await page.getByTestId("new-trigger-btn").click();
    const dialog = page.getByTestId("trigger-dialog");
    await dialog.getByLabel("Name").fill("Issues");
    await dialog.getByLabel("Events from").selectOption("github");
    await dialog.getByLabel("Prompt").fill("Work on issue {{issue.number}}.");
    await expect(page.getByTestId("save-trigger-btn")).toBeDisabled();
    await dialog.getByLabel("Events", { exact: true }).fill("issues.labeled, issues.opened");
    await dialog.getByLabel("Only when").fill("label.name = agent");
    if (process.env.YAAF_SHOTS) await page.screenshot({ animations: "disabled", path: `${process.env.YAAF_SHOTS}/github-trigger.png` });
    await page.getByTestId("save-trigger-btn").click();
    await expect(page.getByTestId("triggers-section")).toContainText("GitHub: issues.labeled, issues.opened");
    await expect(page.getByTestId("trigger-secret-dialog")).toBeHidden();
    expect(saved).toMatchObject({
      source: "github",
      github: { gitAccessId: "git_1", events: ["issues.labeled", "issues.opened"], repositories: [], checkout: true, bots: false },
      conditions: [{ field: "label.name", values: ["agent"] }],
    });
  } finally {
    await deleteAgent(request, agent.id);
  }
});
