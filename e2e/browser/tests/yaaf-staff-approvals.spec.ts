import { expect, test } from "@playwright/test";

const API = "http://127.0.0.1:18080";

// An agent leaves its approvals to the workspace's team. In the embedded chat, the
// person it works for sees that the call waits and gets no buttons. Once the team
// answers, the card shows the outcome.
test("an end user sees a call that waits for the team, without Approve and Reject", async ({ page, request }) => {
  test.setTimeout(120_000);
  const created = await request.post(`${API}/v1/agents`, {
    data: {
      metadata: { name: `staff-approvals-${Date.now()}` },
      instructions: { system: "You are a helpful test assistant." },
      runtime: { harness: "claude-agent-sdk", model: "claude-sonnet-4-6" },
      tools: { builtIn: { memory: true } },
      policies: {
        approvals: { approvers: "staff" },
        toolRules: [{ pattern: "memory:store", action: "approve", reason: "Verify memory writes" }],
      },
      channels: { web: true },
    },
  });
  expect(created.ok()).toBeTruthy();
  const agentId = ((await created.json()) as { id: string }).id;

  try {
    // Studio shows the setting.
    await page.goto(`/agents/${agentId}/build?api=${encodeURIComponent(API)}`);
    await expect(page.getByTestId("approvers-select")).toHaveValue("staff", { timeout: 20_000 });

    const thread = await request.post(`${API}/v1/threads`, { data: { agentId, endUserId: "dana" } });
    const threadId = ((await thread.json()) as { id: string }).id;
    const minted = await request.post(`${API}/v1/auth/end-user-token`, {
      data: { endUserId: "dana", agentIds: [agentId], environment: "dev" },
    });
    const token = ((await minted.json()) as { token: string }).token;
    expect(token).toBeTruthy();

    await page.route(`${API}/staff-approvals-host.html`, (route) =>
      route.fulfill({
        status: 200,
        contentType: "text/html",
        body: `<!doctype html>
<html>
  <head><meta charset="utf-8"><title>Customer portal</title></head>
  <body>
    <script
      src="${API}/yaaf-widget.js"
      data-yaaf-auto="true"
      data-base-url="${API}"
      data-agent-id="${agentId}"
      data-thread-id="${threadId}"
      data-token="${token}"
    ></script>
  </body>
</html>`,
      }),
    );
    await page.goto(`${API}/staff-approvals-host.html`);
    await page.getByTestId("yaaf-widget-launcher").click();
    const panel = page.getByTestId("yaaf-widget-panel");
    await expect(panel.getByTestId("chat-input")).toBeEnabled({ timeout: 15_000 });
    await panel.getByTestId("chat-input").fill("Please save memory");
    await panel.getByTestId("chat-send-btn").click();

    const card = panel.getByTestId("approval-card").first();
    await expect(card).toBeVisible({ timeout: 25_000 });
    await expect(card).toContainText("Waiting for approval");
    await expect(card.getByTestId("approval-waits-for-team")).toBeVisible();
    await expect(card.getByTestId("approve-btn")).toHaveCount(0);
    await expect(card.getByTestId("reject-btn")).toHaveCount(0);
    await expect(card.getByTestId("approval-edit-args-btn")).toHaveCount(0);

    // Her token can't answer it either.
    let mine: { runId: string; callId: string; agentId: string } | undefined;
    await expect
      .poll(async () => {
        const waiting = (await (await request.get(`${API}/v1/approvals`)).json()) as { approvals: (typeof mine & {})[] };
        mine = waiting.approvals.find((a) => a.agentId === agentId);
        return Boolean(mine);
      })
      .toBe(true);
    const own = await request.post(`${API}/v1/runs/${mine!.runId}/approvals/${mine!.callId}`, {
      headers: { Authorization: `Bearer ${token}` },
      data: { approved: true },
    });
    expect(own.status()).toBe(403);
    expect(((await own.json()) as { code: string }).code).toBe("staff_approval");

    // The team answers, and her card shows it.
    const team = await request.post(`${API}/v1/runs/${mine!.runId}/approvals/${mine!.callId}`, { data: { approved: true } });
    expect(team.ok()).toBeTruthy();
    await expect(card.getByTestId("approval-status")).toContainText("approved", { timeout: 25_000 });
  } finally {
    await request.delete(`${API}/v1/agents/${agentId}`).catch(() => {});
  }
});
