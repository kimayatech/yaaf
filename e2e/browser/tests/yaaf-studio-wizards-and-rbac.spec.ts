import { expect, test, type APIRequestContext } from "@playwright/test";
import { uniqueName } from "./studio-helpers";

type Cleanup = (request: APIRequestContext) => Promise<unknown>;
let cleanups: Cleanup[] = [];

test.afterEach(async ({ request }) => {
  const pending = cleanups.reverse();
  cleanups = [];
  for (const undo of pending) {
    await undo(request);
  }
});

test("wizards: edit an existing MCP server with dirty-close guard and save persistence", async ({ page, request }) => {
  const servers = (await (await request.get("/v1/mcp-servers")).json()).servers as { name: string; url: string; id: string }[];
  const sim = servers.find((x) => x.name === "github")!;
  const name = uniqueName("edit-mcp").replace(/[^a-z0-9-]/g, "");

  const createRes = await request.post("/v1/mcp-servers", {
    data: {
      name,
      description: "Initial description",
      url: sim.url,
      transport: "streamable-http",
      auth: { type: "none" },
      enabled: true,
      accessMode: "opt-in",
    },
  });
  expect(createRes.ok(), await createRes.text()).toBeTruthy();
  const created = (await createRes.json()) as { id: string };
  cleanups.push((r) => r.delete(`/v1/mcp-servers/${encodeURIComponent(created.id)}`).catch(() => undefined));

  await page.goto(`/integrations/mcp/${created.id}/edit`);
  await expect(page.getByTestId("cat-mcp-name")).toHaveValue(name);
  await page.locator("#cat-mcp-desc").fill("Updated via edit wizard");

  // Escape prompts before discarding; "Keep editing" keeps the edit intact.
  await page.keyboard.press("Escape");
  await expect(page.getByTestId("wizard-discard")).toBeVisible();
  await page.getByRole("button", { name: "Keep editing" }).click();
  await expect(page.locator("#cat-mcp-desc")).toHaveValue("Updated via edit wizard");

  // Jump to Access step, switch to all agents, and save.
  await page.getByTestId("wizard-step-access").click();
  await page.getByTestId("cat-mcp-access-mode").selectOption("all");
  await page.getByTestId("save-catalog-mcp-btn").click();
  await expect(page).toHaveURL(/\/integrations\?tab=mcp$/);

  const after = (await (await request.get("/v1/mcp-servers")).json()).servers as { id: string; description: string; accessMode: string }[];
  const updated = after.find((s) => s.id === created.id);
  expect(updated?.description).toBe("Updated via edit wizard");
  expect(updated?.accessMode).toBe("all");
});

test("wizards: Slack setup saves configuration and switches card to Connected", async ({ page }) => {
  await page.goto("/channels");
  await page.getByTestId("configure-slack").click();
  await expect(page).toHaveURL(/\/channels\/slack\/setup$/);
  await page.getByTestId("wizard-next").click();
  await expect(page.getByTestId("channel-wizard")).toContainText("/v1/channels/slack/events");
  await page.getByTestId("wizard-next").click();

  await page.locator("#slack-secret").fill("e2e-slack-signing-secret");
  await page.locator("#slack-token").fill("xoxb-e2e-bot-token");
  await page.getByTestId("wizard-next").click();
  await page.getByTestId("channel-save").click();

  await expect(page).toHaveURL(/\/channels$/);
  await expect(page.getByTestId("channel-slack")).toContainText("Connected");
  await expect(page.getByTestId("configure-slack")).toContainText("Edit configuration");
});

test("wizards: direct /agents/new visit keeps manual harness choice when workspace loads slowly", async ({ page }) => {
  let releaseWorkspace!: () => void;
  const workspaceGate = new Promise<void>((resolve) => {
    releaseWorkspace = resolve;
  });
  let wsResolved = false;

  await page.route(
    (u) => u.pathname === "/v1/workspace",
    async (route) => {
      await workspaceGate;
      wsResolved = true;
      await route.continue();
    },
  );

  await page.goto("/agents/new");
  await page.getByTestId("wizard-next").click();
  await page.locator("#new-agent-harness").selectOption("demo");
  await expect(page.locator("#new-agent-harness")).toHaveValue("demo");

  // Now let /v1/workspace resolve; it must NOT overwrite the user's manual demo selection.
  releaseWorkspace();
  await expect.poll(() => wsResolved).toBe(true);
  await page.waitForTimeout(300);
  await expect(page.locator("#new-agent-harness")).toHaveValue("demo");

  // Dirty close via Escape prompts for discard.
  await page.getByTestId("new-agent-name").fill("unsaved-agent");
  await page.keyboard.press("Escape");
  await expect(page.getByTestId("wizard-discard")).toBeVisible();
  await page.getByTestId("wizard-discard").click();
  await expect(page).not.toHaveURL(/\/agents\/new/);
});

test("rbac: viewer and developer roles see permission gates on wizards and secrets tab", async ({ page }) => {
  const mockRole = async (role: "viewer" | "developer") => {
    await page.unroute((u) => u.pathname === "/v1/me");
    await page.route(
      (u) => u.pathname === "/v1/me",
      async (route) => {
        const res = await route.fetch();
        const me = (await res.json()) as { principal: { role: string } };
        me.principal.role = role;
        await route.fulfill({ status: 200, json: me });
      },
    );
  };

  // Viewer: blocked on all four create/setup wizards and sees permission state on ?tab=secrets.
  await mockRole("viewer");
  for (const path of ["/agents/new", "/evals/new", "/integrations/mcp/new", "/channels/slack/setup"]) {
    await page.goto(path);
    await expect(page.getByTestId("wizard-denied"), `viewer should be denied on ${path}`).toBeVisible();
  }
  await page.goto("/integrations?tab=secrets");
  await expect(page.getByTestId("secrets-permission-state")).toBeVisible();

  // Developer: allowed on /agents/new and /evals/new, denied on admin-only MCP and Slack setup.
  await mockRole("developer");
  await page.goto("/agents/new");
  await expect(page.getByTestId("wizard-denied")).toHaveCount(0);
  await expect(page.getByTestId("new-agent-templates")).toBeVisible();

  await page.goto("/evals/new");
  await expect(page.getByTestId("wizard-denied")).toHaveCount(0);

  for (const path of ["/integrations/mcp/new", "/channels/slack/setup"]) {
    await page.goto(path);
    await expect(page.getByTestId("wizard-denied"), `developer should be denied on ${path}`).toBeVisible();
  }
});
