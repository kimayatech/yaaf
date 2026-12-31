import { expect, test } from "@playwright/test";
import { deleteAgent, uniqueName, waitForShell } from "./studio-helpers";

// The setup assistant is an agent whose tools Studio runs in the browser. It plans a
// bundle, Studio asks the person before anything is created, and a yes creates the agent.
test("the setup assistant plans a bundle and applies it after the person agrees", async ({ page, request }) => {
  const name = uniqueName("helper");
  const bundle = {
    name: uniqueName("assistant-made").toLowerCase(),
    version: "1.0.0",
    agents: [{ name: "helper", spec: { metadata: { name }, instructions: { system: "Help." } } }],
  };
  const created: string[] = [];
  try {
    await page.goto("/agents/new?api=http://127.0.0.1:18080");
    await waitForShell(page);
    await page.getByTestId("new-agent-template-assistant").click();
    await page.getByTestId("wizard-next").click();
    await expect(page).toHaveURL(/\/agents\/assistant/);

    // The demo harness can't do this work, so the page asks for a real one.
    await expect(page.getByTestId("setup-assistant-start")).toBeVisible();
    await page.getByTestId("assistant-harness").selectOption("claude-agent-sdk");
    await page.getByTestId("assistant-start").click();
    const chat = page.getByTestId("setup-assistant");
    await expect(chat).toBeVisible();
    const input = chat.locator("textarea").first();

    // A plan changes nothing.
    await input.fill(`call tool: app__plan_bundle ${JSON.stringify({ bundle })}`);
    await input.press("Enter");
    await expect(chat).toContainText("plan_bundle");
    await expect(page.getByTestId("assistant-confirm")).toHaveCount(0);
    const before = (await (await request.get("/v1/agents")).json()) as { agents: { versions: Record<string, { metadata: { name: string } }> }[] };
    expect(JSON.stringify(before)).not.toContain(name);

    // Applying asks first. A no creates nothing.
    await input.fill(`call tool: app__apply_bundle ${JSON.stringify({ bundle })}`);
    await input.press("Enter");
    const confirm = page.getByTestId("assistant-confirm");
    await expect(confirm).toContainText("Create the agent helper");
    await page.getByTestId("assistant-confirm-decline").click();
    await expect(confirm).toHaveCount(0);
    await expect(chat).toContainText("chose not to apply");
    expect(JSON.stringify(await (await request.get("/v1/agents")).json())).not.toContain(name);

    // A yes creates the agent, on the harness the assistant runs on.
    await input.fill(`call tool: app__apply_bundle ${JSON.stringify({ bundle })}`);
    await input.press("Enter");
    await expect(page.getByTestId("assistant-confirm")).toBeVisible();
    await page.getByTestId("assistant-confirm-apply").click();
    await expect
      .poll(async () => JSON.stringify(await (await request.get("/v1/agents")).json()))
      .toContain(name);
  } finally {
    const all = (await (await request.get("/v1/agents")).json()) as {
      agents: { id: string; latestVersion: number; versions: Record<string, { metadata: { name: string; labels?: Record<string, string> } }> }[];
    };
    for (const a of all.agents) {
      const meta = a.versions[String(a.latestVersion)]?.metadata;
      if (meta?.name === name || meta?.labels?.["yaaf.ai/setup-assistant"] === "true") created.push(a.id);
    }
    for (const id of created) await deleteAgent(request, id);
  }
});
