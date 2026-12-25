import { expect, test } from "@playwright/test";

const API = "http://127.0.0.1:18080";

test("UI Kit extensions: file upload, artifact viewer panel, editable HITL approval args, and floating <script> widget", async ({
  page,
  context,
  request,
}) => {
  test.setTimeout(120_000);

  // Create an isolated agent with memory_store gated by HITL approval so this test is
  // completely independent of mutations made by earlier tests against ops-copilot.
  const createResp = await request.post(`${API}/v1/agents`, {
    data: {
      metadata: {
        name: `uikit-ext-${Date.now()}`,
        description: "Isolated agent for UI Kit extensions E2E",
      },
      instructions: { system: "You are a helpful test assistant." },
      runtime: { harness: "claude-agent-sdk", model: "claude-sonnet-4-6" },
      tools: {
        builtIn: {
          memory: true,
          workspace: { enabled: true, persistence: "thread" },
        },
      },
      policies: {
        approvals: { requireApprovalFor: ["memory:store"] },
        toolRules: [
          { id: "r_allow_mem_search", pattern: "memory:search", action: "allow" },
          { id: "r_approve_mem_store", pattern: "memory:store", action: "approve", reason: "Verify memory writes" },
        ],
      },
      channels: { web: true },
    },
  });
  expect(createResp.ok()).toBeTruthy();
  const created = (await createResp.json()) as { id: string };
  const agentId = created.id;

  try {
    // 1. Open Studio's embedded @yaaf-ai/react chat on our isolated agent and start a thread.
    await page.goto(`/agents/${agentId}/build?api=${encodeURIComponent(API)}`);
    await expect(page.getByTestId("yaaf-chat")).toBeVisible({ timeout: 20_000 });

    // Send an initial greeting so Studio creates the thread and mounts <YaafChat>.
    await page.getByTestId("chat-input").fill("Hello extensions agent");
    await page.getByTestId("chat-send-btn").click();
    await expect(page.getByTestId("assistant-message").first()).toContainText("Hello extensions agent", {
      timeout: 25_000,
    });
    await expect(page.getByTestId("chat-attach-btn")).toBeVisible();

    // 2. Upload a real file attachment via the composer file input.
    await page.getByTestId("chat-file-input").setInputFiles({
      name: "incident-notes.md",
      mimeType: "text/markdown",
      buffer: Buffer.from("# Incident Summary\n\nRoot cause: stale cache entry in eu-west-1.\n"),
    });

    await expect(page.getByTestId("attached-file-chip")).toContainText("incident-notes.md");
    await expect(page.getByTestId("artifacts-toggle-btn")).toContainText("Artifacts (1)");

    // 3. Open the Artifact Viewer side-panel and verify live markdown preview from Control Plane.
    await page.getByTestId("artifacts-toggle-btn").click();
    const panel = page.getByTestId("artifact-viewer-panel");
    await expect(panel).toBeVisible();
    await expect(panel.getByTestId("artifact-preview")).toContainText("Incident Summary");
    await expect(panel.getByTestId("artifact-preview")).toContainText("stale cache entry in eu-west-1");
    await page.getByTestId("artifact-panel-close").click();
    await expect(panel).toHaveCount(0);

    // 4. Trigger HITL approval card on memory_store, edit the tool arguments JSON, and approve with edited args.
    await page.getByTestId("chat-input").fill("Please save memory");
    await page.getByTestId("chat-send-btn").click();

    const approvalCard = page.getByTestId("approval-card").first();
    await expect(approvalCard).toBeVisible({ timeout: 25_000 });
    await approvalCard.getByTestId("approval-edit-args-btn").click();

    const editor = approvalCard.getByTestId("approval-args-editor");
    await expect(editor).toBeVisible();
    await editor.fill(JSON.stringify({ key: "release_note", value: "EDITED_IN_BROWSER_E2E" }, null, 2));
    await approvalCard.getByTestId("approve-btn").click();

    await expect(approvalCard.getByTestId("approval-status")).toHaveAttribute("data-decision", "approved", {
      timeout: 20_000,
    });
    await expect(page.getByTestId("trace-inspector")).toContainText("interrupt.approval_resolved", {
      timeout: 25_000,
    });
    await expect(page.getByTestId("assistant-message").last()).toContainText("EDITED_IN_BROWSER_E2E", {
      timeout: 25_000,
    });

    // 5. Verify the standalone drop-in floating <script src="/yaaf-widget.js"> widget on a blank host page!
    const widgetPage = await context.newPage();
    await widgetPage.route(`${API}/widget-host.html`, async (route) => {
      await route.fulfill({
        status: 200,
        contentType: "text/html",
        body: `<!doctype html>
<html>
  <head><meta charset="utf-8"><title>Host SaaS App</title></head>
  <body>
    <h1>Customer Portal</h1>
    <script
      src="${API}/yaaf-widget.js"
      data-yaaf-auto="true"
      data-base-url="${API}"
      data-agent-id="${agentId}"
      data-title="Support Copilot"
      data-launcher-label="Ask Support"
      data-theme="light"
    ></script>
  </body>
</html>`,
      });
    });

    await widgetPage.goto(`${API}/widget-host.html`);
    const launcher = widgetPage.getByTestId("yaaf-widget-launcher");
    await expect(launcher).toBeVisible({ timeout: 15_000 });
    await expect(launcher).toContainText("Ask Support");

    await launcher.click();
    const widgetPanel = widgetPage.getByTestId("yaaf-widget-panel");
    await expect(widgetPanel).toBeVisible();
    await expect(widgetPanel).toContainText("Support Copilot");

    const widgetInput = widgetPanel.getByTestId("chat-input");
    await expect(widgetInput).toBeEnabled({ timeout: 15_000 });
    await widgetInput.fill("Remember secret code: WIDGET-777");
    await widgetPanel.getByTestId("chat-send-btn").click();

    await expect(widgetPanel.getByTestId("assistant-message").first()).toContainText("WIDGET-777", {
      timeout: 25_000,
    });
    await widgetPage.close();
  } finally {
    await request.delete(`${API}/v1/agents/${agentId}`).catch(() => {});
  }
});
