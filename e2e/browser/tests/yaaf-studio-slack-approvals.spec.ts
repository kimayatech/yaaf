import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import { expect, test } from "@playwright/test";
import { deleteAgent, testSpec, uniqueName, waitForShell } from "./studio-helpers";

// An admin names a Slack channel for approvals in Studio. A run nobody watches then asks
// there, and after the answer from the Approvals page the Slack message says so.
test("a waiting approval is posted to the Slack channel chosen in Studio, and updated when answered", async ({ page, request }) => {
  const calls: { method: string; body: Record<string, any> }[] = [];
  const slack = createServer((req, res) => {
    let raw = "";
    req.on("data", (c) => (raw += c));
    req.on("end", () => {
      calls.push({ method: (req.url ?? "").replace(/^\//, ""), body: JSON.parse(raw || "{}") });
      res.setHeader("Content-Type", "application/json");
      res.end(JSON.stringify({ ok: true, ts: "1700000000.0042" }));
    });
  });
  await new Promise<void>((done) => slack.listen(0, "127.0.0.1", done));
  const slackUrl = `http://127.0.0.1:${(slack.address() as AddressInfo).port}`;

  const name = uniqueName("slack-approvals");
  const created = await request.post("/v1/agents", {
    data: testSpec(name, {
      tools: { builtIn: { memory: true, workspace: { enabled: false } } },
      policies: { toolRules: [{ pattern: "memory_store", action: "approve" }], budgets: { sandboxTimeoutSec: 300 } },
    }),
  });
  expect(created.ok()).toBeTruthy();
  const agent = (await created.json()) as { id: string };
  const before = ((await (await request.get("/v1/channels")).json()) as { channels: { channel: string; configured: boolean }[] }).channels;
  const wasConfigured = before.find((c) => c.channel === "slack")?.configured;
  const configured = await request.post("/v1/channels/slack/config", {
    data: { signingSecret: "e2e-slack-signing-secret", botToken: "xoxb-e2e-bot-token", apiBaseUrl: slackUrl, defaultAgentId: agent.id },
  });
  expect(configured.ok()).toBeTruthy();

  try {
    await page.goto("/channels?api=http://127.0.0.1:18080");
    await waitForShell(page);
    const card = page.getByTestId("slack-approvals");
    await expect(card).toContainText("Off");
    // A channel's name isn't its id, and the server says what it wants.
    await page.getByTestId("slack-approvals-channel").fill("#approvals");
    await page.getByTestId("slack-approvals-save").click();
    await expect(page.getByText("give the channel's id").first()).toBeVisible();
    await page.getByTestId("slack-approvals-channel").fill("C0APPROVALS");
    await page.getByTestId("slack-approvals-save").click();
    await expect(card).toContainText("On");
    // Saving made the bot post one line there, which shows that it can.
    await expect.poll(() => calls.length).toBe(1);
    expect(calls[0].body.channel).toBe("C0APPROVALS");
    expect(calls[0].body.blocks).toBeUndefined();
    calls.length = 0;

    const started = await request.post(`/v1/agents/${agent.id}/runs`, {
      data: { prompt: `call tool: memory_store {"key":"drink","value":"likes tea"}`, endUserId: "ada" },
    });
    expect(started.status()).toBe(202);
    const run = (await started.json()) as { id: string };
    await expect.poll(() => calls.length).toBe(1);
    expect(calls[0].method).toBe("chat.postMessage");
    expect(calls[0].body.channel).toBe("C0APPROVALS");
    const asked = JSON.stringify(calls[0].body.blocks);
    expect(asked).toContain("Approval needed");
    expect(asked).toContain(name);
    expect(asked).toContain("likes tea");
    expect(asked).toContain(`${run.id}|`);

    // Answered in Studio: the run goes on and the Slack message loses its buttons.
    await page.getByTestId("nav-approvals").click();
    const item = page.getByTestId("approval-item").filter({ hasText: name });
    await item.getByTestId("approval-item-approve").click();
    await expect.poll(async () => ((await (await request.get(`/v1/runs/${run.id}`)).json()) as { status: string }).status).toBe("completed");
    await expect.poll(() => calls.length).toBe(2);
    expect(calls[1].method).toBe("chat.update");
    expect(calls[1].body.ts).toBe("1700000000.0042");
    expect(calls[1].body.text).toContain("Approved");
    expect(calls[1].body.blocks).toHaveLength(1);

    // Turned off again, nothing more is posted.
    await page.getByTestId("nav-channels").click();
    await page.getByTestId("slack-approvals-off").click();
    await expect(card).toContainText("Off");
    await expect(page.getByTestId("slack-approvals-channel")).toHaveValue("");
  } finally {
    await request.put("/v1/channels/slack/approvals", { data: { channel: "" } });
    if (!wasConfigured) await request.delete("/v1/channels/slack/config");
    await deleteAgent(request, agent.id);
    await new Promise((done) => slack.close(done));
  }
});
