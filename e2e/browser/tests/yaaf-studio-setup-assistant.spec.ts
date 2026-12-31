import { expect, test } from "@playwright/test";
import { deleteAgent, uniqueName, waitForShell } from "./studio-helpers";

// The setup assistant is an agent whose tools Studio runs in the browser. It plans a
// bundle, Studio asks the person before anything is created, and a yes creates the agent.
test("the setup assistant plans a bundle and applies it after the person agrees", async ({ page, request }) => {
  const name = uniqueName("helper");
  const bundle = {
    name: uniqueName("assistant-made").toLowerCase(),
    version: "1.0.0",
    toolServers: [{ name: "orders", url: "https://tools.example.com/mcp", auth: { type: "workspace-secret", secretRef: "orders-key" } }],
    agents: [
      {
        name: "helper",
        toolServers: ["orders"],
        spec: { metadata: { name }, instructions: { system: "Help." }, policies: { approvals: {}, defaultAction: "approve" } },
      },
    ],
    schedules: [{ name: "weekly", agent: "helper", cron: "0 9 * * 1", prompt: "Report.", enabled: false }],
    triggers: [{ name: "new-ticket", agent: "helper", prompt: "Look at {{ticket.title}}", enabled: false }],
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
    // The card says what the person agrees to: where a new tool server is and which secret
    // it is sent, when the schedule runs and that it starts off, and what the agent's
    // tools do without a rule.
    await expect(confirm.getByTestId("assistant-confirm-facts-toolServer")).toHaveText(
      "https://tools.example.com/mcp, sends the workspace secret orders-key",
    );
    await expect(confirm.getByTestId("assistant-confirm-facts-schedule")).toHaveText("0 9 * * 1 (UTC), starts switched off");
    await expect(confirm.getByTestId("assistant-confirm-facts-trigger")).toHaveText("Starts on a signed webhook, runs the agent's dev version, at most 200 runs a day, starts switched off");
    await expect(confirm.getByTestId("assistant-confirm-facts-agent")).toContainText("wait for approval");
    await page.getByTestId("assistant-confirm-decline").click();
    await expect(confirm).toHaveCount(0);
    await expect(chat).toContainText("chose not to apply");
    expect(JSON.stringify(await (await request.get("/v1/agents")).json())).not.toContain(name);

    // Stopping the run takes the question away with it: a late Apply can't create anything.
    await input.fill(`call tool: app__apply_bundle ${JSON.stringify({ bundle })}`);
    await input.press("Enter");
    await expect(confirm).toBeVisible();
    await chat.getByTestId("chat-stop-btn").click();
    await expect(confirm).toHaveCount(0);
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
    // The trigger, the schedule and the tool server the bundle made go too.
    const triggers = (await (await request.get("/v1/triggers")).json()) as { triggers?: { id: string; agentId: string }[] };
    for (const tr of triggers.triggers ?? []) {
      if (created.includes(tr.agentId)) await request.delete(`/v1/triggers/${tr.id}`).catch(() => {});
    }
    const schedules = (await (await request.get("/v1/schedules")).json()) as { schedules?: { id: string; agentId: string }[] };
    for (const sch of schedules.schedules ?? []) {
      if (created.includes(sch.agentId)) await request.delete(`/v1/schedules/${sch.id}`).catch(() => {});
    }
    for (const id of created) await deleteAgent(request, id);
    const servers = (await (await request.get("/v1/mcp-servers")).json()) as { servers?: { id: string; name: string; url: string }[] };
    for (const srv of servers.servers ?? []) {
      if (srv.name === "orders" && srv.url === "https://tools.example.com/mcp") await request.delete(`/v1/mcp-servers/${srv.id}`).catch(() => {});
    }
  }
});
