import { expect, test, type APIRequestContext, type APIResponse } from "@playwright/test";
import { deleteAgent, testSpec, uniqueName } from "./studio-helpers";

// These specs share one e2e server with every other spec, so anything they
// create or change (webhooks, limits and budget, MCP servers, agents) is undone
// after each test, pass or fail. Tests register undo steps as they go.
type Cleanup = (request: APIRequestContext) => Promise<unknown>;
let cleanups: Cleanup[] = [];

test.afterEach(async ({ request }) => {
  const pending = cleanups.reverse();
  cleanups = [];
  const errors: unknown[] = [];
  for (const undo of pending) {
    try {
      await undo(request);
    } catch (err) {
      errors.push(err);
    }
  }
  if (errors.length) throw new AggregateError(errors, `${errors.length} cleanup step(s) failed`);
});

async function ok(res: Promise<APIResponse>, what: string): Promise<APIResponse> {
  const r = await res;
  if (!r.ok()) throw new Error(`${what}: ${r.status()} ${await r.text()}`);
  return r;
}

async function deleteWebhooksTo(request: APIRequestContext, url: string) {
  const res = await ok(request.get("/v1/webhooks"), "list webhooks");
  const hooks = ((await res.json()).webhooks ?? []) as { id: string; url: string }[];
  for (const h of hooks.filter((x) => x.url === url)) {
    await ok(request.delete(`/v1/webhooks/${encodeURIComponent(h.id)}`), `delete webhook ${h.id}`);
  }
}

async function deleteMCPServersNamed(request: APIRequestContext, name: string) {
  const res = await ok(request.get("/v1/mcp-servers"), "list MCP servers");
  const servers = ((await res.json()).servers ?? []) as { id: string; name: string }[];
  for (const srv of servers.filter((x) => x.name === name)) {
    const del = await request.delete(`/v1/mcp-servers/${encodeURIComponent(srv.id)}`);
    // The test deletes it itself on success; a 404 here just means it's gone.
    if (!del.ok() && del.status() !== 404) throw new Error(`delete MCP server ${srv.id}: ${del.status()} ${await del.text()}`);
  }
}

test("sidebar groups pages by job and old settings links redirect", async ({ page }) => {
  await page.goto("/");
  for (const id of ["nav-agents", "nav-evals", "nav-integrations", "nav-developers", "nav-threads", "nav-runs", "nav-usage", "nav-settings"]) {
    await expect(page.getByTestId(id)).toBeVisible();
  }
  await page.goto("/settings?tab=keys");
  await expect(page).toHaveURL(/\/developers\?tab=keys/);
  await expect(page.getByTestId("create-api-key-btn")).toBeVisible();
  // Integrations tabs are linkable; Model providers is the default.
  await page.goto("/integrations?tab=governance");
  await expect(page.getByTestId("integrations-tab-governance")).toHaveAttribute("data-state", "active");
  await page.getByTestId("integrations-tab-mcp").click();
  await expect(page).toHaveURL(/tab=mcp/);
});

test("developers: embed guide and a webhook whose secret is shown once", async ({ page }) => {
  await page.goto("/developers?tab=embed");
  await expect(page.getByTestId("embed-server-snippet")).toContainText("/v1/auth/end-user-token");
  await expect(page.getByTestId("embed-client-snippet")).toContainText("<YaafChat");

  await page.getByTestId("developers-tab-webhooks").click();
  await page.getByTestId("create-webhook-btn").click();
  const url = `https://hooks.example.com/${uniqueName("yaaf")}`;
  cleanups.push((request) => deleteWebhooksTo(request, url));
  await page.getByTestId("webhook-url").fill(url);
  await page.getByTestId("webhook-event-approval.required").click();
  await page.getByTestId("create-webhook-confirm").click();
  await expect(page.getByTestId("webhook-secret")).toHaveValue(/^whsec_/);
  await page.keyboard.press("Escape");
  const row = page.getByTestId("webhook-row").filter({ hasText: url });
  await expect(row).toContainText("approval.required");
  await expect(row).toContainText("run.completed");

  // Re-opening "Add webhook" must show the form, never the previous webhook's secret.
  await page.getByTestId("create-webhook-btn").click();
  await expect(page.getByTestId("webhook-url")).toBeVisible();
  await expect(page.getByTestId("webhook-secret")).toHaveCount(0);
  await page.keyboard.press("Escape");

  // Send a test event (intercepted cleanly) and delete the webhook through the UI.
  await page.route(
    (u) => u.pathname.endsWith("/test") && u.pathname.startsWith("/v1/webhooks/"),
    (route) => route.fulfill({ status: 200, json: { delivered: true, status: 200 } }),
  );
  await row.getByTestId("test-webhook-btn").click();
  await expect(page.getByTestId("toast").last()).toContainText("Test event delivered");

  await row.getByRole("button", { name: "Delete" }).click();
  await page.getByRole("button", { name: "Delete webhook" }).click();
  await expect(page.getByTestId("toast").last()).toContainText("Webhook deleted");
  await expect(row).toHaveCount(0);
});

test("developers: trace export keeps header values secret and can be tested and removed", async ({ page }) => {
  cleanups.push((request) => ok(request.delete("/v1/trace-export"), "delete trace export"));
  await page.goto("/developers?tab=traces");
  await page.getByTestId("trace-export-endpoint").fill("https://otel.example.com");
  await page.getByLabel("Header 1 name").fill("authorization");
  await page.getByLabel("Header 1 value").fill("Bearer s3cret");
  await page.getByTestId("trace-export-save").click();
  await expect(page.getByTestId("toast").last()).toContainText("Trace export saved");
  await expect(page.getByTestId("trace-export-endpoint")).toHaveValue("https://otel.example.com/v1/traces");
  await expect(page.getByTestId("trace-export-saved-headers")).toContainText("Authorization");
  await page.reload();
  await expect(page.getByTestId("trace-export-saved-headers")).toContainText("Authorization");
  expect(await page.content()).not.toContain("s3cret");

  // Changing something else keeps the saved headers.
  await page.getByLabel("Leave out user ids and error messages").click();
  await page.getByTestId("trace-export-save").click();
  await expect(page.getByTestId("trace-export-save")).toBeDisabled();
  await expect(page.getByTestId("trace-export-saved-headers")).toContainText("Authorization");

  await page.route(
    (u) => u.pathname === "/v1/trace-export/test",
    (route) => route.fulfill({ status: 200, json: { delivered: false, status: 401, traceId: "x", error: "collector answered 401" } }),
  );
  await page.getByTestId("trace-export-test").click();
  await expect(page.getByTestId("toast").last()).toContainText("collector answered 401");

  await page.getByTestId("trace-export-remove").click();
  await page.getByTestId("trace-export-remove-confirm").click();
  await expect(page.getByTestId("trace-export-endpoint")).toHaveValue("");
});

test("settings: per-user limits and a monthly budget", async ({ page }) => {
  const before = (await (await ok(page.request.get("/v1/workspace"), "get workspace")).json()) as {
    retentionDays?: number;
    endUserLimits?: { runsPerMinute?: number; runsPerDay?: number };
    monthlyBudgetUsd?: number;
  };
  cleanups.push((request) =>
    ok(
      request.put("/v1/workspace", {
        data: {
          retentionDays: before.retentionDays ?? 0,
          endUserLimits: { runsPerMinute: before.endUserLimits?.runsPerMinute ?? 0, runsPerDay: before.endUserLimits?.runsPerDay ?? 0 },
          monthlyBudgetUsd: before.monthlyBudgetUsd ?? 0,
        },
      }),
      "restore workspace limits and budget",
    ),
  );
  await page.goto("/settings?tab=limits");
  await page.getByTestId("limit-per-minute").fill("30");
  await page.getByTestId("monthly-budget").fill("250");
  await page.getByTestId("save-limits").click();
  await expect(page.getByTestId("toast").last()).toContainText("Limits saved");
  await page.reload();
  await expect(page.getByTestId("limit-per-minute")).toHaveValue("30");
  await expect(page.getByTestId("monthly-budget")).toHaveValue("250");
  // Regression check: saving Limits & budget must not wipe General retentionDays to 0.
  await page.getByTestId("settings-tab-general").click();
  await expect(page.locator("#ws-retention")).toHaveValue(String(before.retentionDays ?? 30));
  await page.goto("/usage");
  await expect(page.getByTestId("budget-banner")).toContainText("$250");
  // Clear them so other specs aren't limited.
  await page.goto("/settings?tab=limits");
  await page.getByTestId("limit-per-minute").fill("");
  await page.getByTestId("monthly-budget").fill("");
  await page.getByTestId("save-limits").click();
  await expect(page.getByTestId("toast").last()).toContainText("Limits saved");
});

test("evals: run a test set on the demo harness and compare targets", async ({ page, request }) => {
  const res = await request.post("/v1/agents", { data: testSpec(uniqueName("e2e-eval"), { runtime: { harness: "demo", model: "demo" } }) });
  const agent = await res.json();
  cleanups.push((request) => deleteAgent(request, agent.id));
  await page.goto(`/agents/${agent.id}/evals`);
  await page.getByTestId("new-eval-btn").click();
  // Opened from an agent, the wizard starts at the test cases; the name is on step 1.
  await expect(page).toHaveURL(/\/evals\/new\?agentId=/);
  await page.getByTestId("wizard-step-agent").click();
  await page.getByTestId("eval-name").fill("Smoke");
  await page.getByTestId("wizard-next").click();
  await page.getByTestId("eval-case-input").fill("reset my password");
  await page.getByTestId("eval-case-contains").fill("reset my password");
  await page.getByTestId("add-eval-case").click();
  await page.getByTestId("eval-case-input").nth(1).fill("hello");
  await page.getByTestId("eval-case-contains").nth(1).fill("banana");
  await page.getByTestId("wizard-next").click();
  await expect(page.getByTestId("eval-target-row")).toHaveCount(1);
  await page.getByTestId("wizard-next").click();
  await expect(page.getByTestId("eval-review")).toContainText('contains "banana"');
  await page.getByTestId("start-eval-btn").click();
  await expect(page).toHaveURL(/\/evals\/evl_/);
  await expect(page.getByTestId("eval-summary")).toContainText("50%", { timeout: 30_000 });
  await expect(page.getByTestId("eval-result-row").filter({ hasText: 'missing "banana"' })).toBeVisible();
  await page.getByTestId("nav-evals").click();
  await expect(page.getByTestId("eval-row").filter({ hasText: "Smoke" })).toBeVisible();
});

test("wizards: connect an MCP server with a discovery test", async ({ page, request }) => {
  const servers = (await (await request.get("/v1/mcp-servers")).json()).servers as { name: string; url: string; id: string }[];
  const sim = servers.find((x) => x.name === "github")!;
  const name = uniqueName("wiz-mcp").replace(/[^a-z0-9-]/g, "");
  cleanups.push((request) => deleteMCPServersNamed(request, name));
  await page.goto("/integrations?tab=mcp");
  await page.getByTestId("connect-mcp-btn").click();
  await expect(page).toHaveURL(/\/integrations\/mcp\/new$/);
  await expect(page.getByTestId("wizard-next")).toBeDisabled();
  await page.getByTestId("cat-mcp-name").fill(name);
  await page.getByTestId("cat-mcp-url").fill(sim.url);
  await page.getByTestId("wizard-next").click();
  await page.getByTestId("cat-mcp-auth-none").click();
  await page.getByTestId("wizard-next").click();
  // Entering the test step runs discovery.
  await expect(page.getByTestId("mcp-test-result")).toContainText("tools discovered");
  await page.getByTestId("wizard-next").click();
  await page.getByTestId("save-catalog-mcp-btn").click();
  await expect(page).toHaveURL(/\/integrations\?tab=mcp$/);
  const after = (await (await request.get("/v1/mcp-servers")).json()).servers as { name: string; id: string; accessMode: string }[];
  const created = after.find((x) => x.name === name)!;
  expect(created.accessMode).not.toBe("all");
  await request.delete(`/v1/mcp-servers/${created.id}`);
});

test("wizards: Teams setup walks through each step and discards on close", async ({ page }) => {
  await page.goto("/channels");
  await page.getByTestId("configure-teams").click();
  await expect(page).toHaveURL(/\/channels\/teams\/setup$/);
  await expect(page.getByTestId("wizard-progress")).toHaveText("Step 1 of 4");
  await page.getByTestId("wizard-next").click();
  await expect(page.getByTestId("channel-wizard")).toContainText("/v1/channels/teams/messages");
  await page.getByTestId("wizard-next").click();
  await page.locator("#teams-app").fill("00000000-wizard-test");
  // Closing with unsaved input asks first.
  await page.getByTestId("wizard-close").click();
  await page.getByTestId("wizard-discard").click();
  await expect(page).toHaveURL(/\/channels$/);
});

test("wizards: pasted eval JSON is checked and Escape asks before discarding", async ({ page }) => {
  await page.goto("/evals/new?agentId=agt_ops_copilot");
  await page.getByText("Paste JSON", { exact: true }).click();
  await page.getByTestId("eval-json").fill('{"cases":[{"input":"x","expect":{"contains":"30 days"}}]}');
  await expect(page.getByText('Case 1: "contains" must be a list of strings.')).toBeVisible();
  await expect(page.getByTestId("wizard-next")).toBeDisabled();
  await page.keyboard.press("Escape");
  await expect(page.getByTestId("wizard-discard")).toBeVisible();
  await page.getByTestId("wizard-discard").click();
  await expect(page).not.toHaveURL(/\/evals\/new/);
});

test("evals: multi-target comparison with decimal latency, filter, and trace drill-down", async ({ page, request }) => {
  const res = await ok(
    request.post("/v1/agents", { data: testSpec(uniqueName("e2e-multi-eval"), { runtime: { harness: "demo", model: "demo" } }) }),
    "create demo agent",
  );
  const agent = await res.json();
  cleanups.push((r) => deleteAgent(r, agent.id));
  await ok(
    request.post(`/v1/agents/${agent.id}/promote`, { data: { environment: "prod", version: 1, note: "eval baseline" } }),
    "promote v1 to prod",
  );

  await page.goto(`/evals/new?agentId=${agent.id}`);
  await page.getByTestId("eval-case-input").fill("refund policy");
  await page.getByTestId("eval-case-contains").fill("refund policy");
  // Decimal seconds must round cleanly to int64 ms instead of failing with HTTP 400.
  await page.getByTestId("eval-case-max-seconds").fill("5.5");
  await page.getByTestId("add-eval-case").click();
  await page.getByTestId("eval-case-input").nth(1).fill("hello");
  await page.getByTestId("eval-case-contains").nth(1).fill("definitely-missing");

  // With prod deployed, the Targets step pre-populates prod (baseline) and dev (candidate).
  await page.getByTestId("wizard-next").click();
  await expect(page.getByTestId("eval-target-row")).toHaveCount(2);
  await expect(page.locator("#eval-tkind-0")).toHaveValue("env:prod");
  await expect(page.locator("#eval-tkind-1")).toHaveValue("env:dev");

  await page.getByTestId("wizard-next").click();
  await page.getByTestId("start-eval-btn").click();
  await expect(page).toHaveURL(/\/evals\/evl_/);

  // Both target rows appear in the summary table, and 4 case rows (2 cases x 2 targets) finish.
  await expect(page.getByTestId("eval-summary").locator("tbody tr")).toHaveCount(2, { timeout: 30_000 });
  await expect(page.getByTestId("eval-result-row")).toHaveCount(4, { timeout: 30_000 });

  // Filtering to "Not passing" shows only the 2 failing rows.
  await page.getByRole("radio", { name: "Not passing" }).click();
  await expect(page.getByTestId("eval-result-row")).toHaveCount(2);

  // Follow a case's "View trace" link into the RunDetail trace page.
  await page.getByRole("link", { name: "View trace" }).first().click();
  await expect(page).toHaveURL(/\/runs\/run_/);
});

test("evals: 402 budget and 429 limit errors surface server reasons clearly", async ({ page, request }) => {
  const res = await ok(
    request.post("/v1/agents", { data: testSpec(uniqueName("e2e-err-eval"), { runtime: { harness: "demo", model: "demo" } }) }),
    "create demo agent",
  );
  const agent = await res.json();
  cleanups.push((r) => deleteAgent(r, agent.id));

  await page.goto(`/evals/new?agentId=${agent.id}`);
  await page.getByTestId("eval-case-input").fill("budget test");
  await page.getByTestId("wizard-next").click();
  await page.getByTestId("wizard-next").click();

  // First submission: simulate 402 monthly budget reached.
  await page.route(
    (u) => u.pathname === "/v1/evals",
    (route) =>
      route.request().method() === "POST"
        ? route.fulfill({ status: 402, json: { error: "monthly budget of $5.00 reached" } })
        : route.continue(),
  );
  await page.getByTestId("start-eval-btn").click();
  await expect(page.getByTestId("toast").last()).toContainText("monthly budget of $5.00 reached");

  // Second submission: simulate 429 concurrency cap reached.
  await page.unroute((u) => u.pathname === "/v1/evals");
  await page.route(
    (u) => u.pathname === "/v1/evals",
    (route) =>
      route.request().method() === "POST"
        ? route.fulfill({ status: 429, json: { error: "3 evals are already running for this workspace" } })
        : route.continue(),
  );
  await page.getByTestId("start-eval-btn").click();
  await expect(page.getByTestId("toast").last()).toContainText("3 evals are already running");
});
