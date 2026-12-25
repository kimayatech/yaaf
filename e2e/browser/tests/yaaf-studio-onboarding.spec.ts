import { expect, test } from "@playwright/test";
import { deleteAgent, testSpec, uniqueName } from "./studio-helpers";

test("Home shows model readiness and a dismissable getting-started checklist", async ({ page }) => {
  // Start from a fresh, undismissed checklist exactly once: sessionStorage
  // survives the reload below, so the init script does not undo the dismissal.
  await page.addInitScript(() => {
    if (sessionStorage.getItem("e2e.setup.reset")) return;
    sessionStorage.setItem("e2e.setup.reset", "1");
    localStorage.removeItem("yaaf.setup.dismissed");
  });
  // The checklist hides itself once there is a model, an agent and a reply,
  // which earlier specs produce on this shared server. Serve Home an empty run
  // list so the card is always shown (no reply yet) and only dismissal can
  // hide it, before and after the reload.
  await page.route(
    (url) => url.pathname === "/v1/runs",
    (route) => route.fulfill({ json: { runs: [], total: 0 } }),
  );
  await page.goto("/");
  await expect(page.getByTestId("home-harnesses-ready")).toContainText("/ 6");
  const checklist = page.getByTestId("setup-checklist");
  await expect(checklist).toBeVisible();
  // The E2E server has simulator keys for every provider, so step 1 is done
  // and the reply step is not (no runs).
  await expect(page.getByTestId("setup-step-model")).toHaveAttribute("data-done", "true");
  await expect(page.getByTestId("setup-step-reply")).not.toHaveAttribute("data-done", "true");

  await page.getByTestId("setup-dismiss").click();
  await expect(checklist).toHaveCount(0);
  await expect.poll(() => page.evaluate(() => localStorage.getItem("yaaf.setup.dismissed"))).toBe("1");

  // Wait for the data the checklist renders from (models, agents, runs), so
  // the "still hidden" check below runs after it could have reappeared.
  const loaded = Promise.all(
    ["/v1/models", "/v1/agents", "/v1/runs"].map((p) =>
      page.waitForResponse((r) => new URL(r.url()).pathname === p),
    ),
  );
  await page.reload();
  await loaded;
  await expect(page.getByTestId("home-harnesses-ready")).toContainText("/ 6");
  await expect(page.getByTestId("stat-agents")).toBeVisible();
  expect(await page.evaluate(() => localStorage.getItem("yaaf.setup.dismissed"))).toBe("1");
  await expect(checklist).toHaveCount(0);
});

test("an agent on the demo harness replies with no model key", async ({ page, request }) => {
  const res = await request.post("/v1/agents", {
    data: testSpec(uniqueName("e2e-demo"), { runtime: { harness: "demo", model: "demo" } }),
  });
  expect(res.ok()).toBeTruthy();
  const agent = await res.json();
  try {
    expect(agent.environments?.prod, "new agents start on dev only").toBeUndefined();

    await page.goto(`/agents/${agent.id}/test`);
    await expect(page.getByTestId("provider-setup-notice")).toHaveCount(0);
    await page.getByTestId("chat-input").fill("Hello demo");
    await page.getByTestId("chat-send-btn").click();
    await expect(page.getByTestId("chat-messages")).toContainText("running on yaaf's demo harness");
    await expect(page.getByTestId("chat-messages")).toContainText('You said: "Hello demo"');
  } finally {
    await deleteAgent(request, agent.id);
  }
});

test("missing provider key shows setup notice and switching to demo clears it", async ({ page, request }) => {
  const res = await request.post("/v1/agents", {
    data: testSpec(uniqueName("e2e-nokey"), { runtime: { harness: "claude-agent-sdk", model: "claude-sonnet-5-5" } }),
  });
  expect(res.ok()).toBeTruthy();
  const agent = await res.json();
  try {
    // Simulate a fresh install where Anthropic has no key configured yet.
    await page.route(
      (url) => url.pathname === "/v1/models",
      async (route) => {
        const upstream = await route.fetch();
        const body = (await upstream.json()) as { harnesses: Array<{ harness: string; ready: boolean }> };
        for (const h of body.harnesses) {
          if (h.harness === "claude-agent-sdk") h.ready = false;
        }
        await route.fulfill({ status: 200, json: body });
      },
    );

    await page.goto(`/agents/${agent.id}/test`);
    await expect(page.getByTestId("provider-setup-notice")).toBeVisible();
    await expect(page.getByTestId("provider-setup-add-key")).toBeVisible();
    await page.getByTestId("provider-setup-use-demo").click();

    await expect(page.getByTestId("provider-setup-notice")).toHaveCount(0);
    await page.getByTestId("chat-input").fill("Switched to demo");
    await page.getByTestId("chat-send-btn").click();
    await expect(page.getByTestId("chat-messages")).toContainText('You said: "Switched to demo"');
  } finally {
    await deleteAgent(request, agent.id);
  }
});

test("setup asks for the organization, then the cluster, then model keys", async ({ page }) => {
  // A fresh install, simulated so the shared server's workspace is untouched.
  const workspace: Record<string, unknown> = {
    id: "default",
    name: "Default workspace",
    defaultHarness: "claude-agent-sdk",
    defaultModel: "claude-sonnet-5-5",
    retentionDays: 30,
  };
  const now = new Date().toISOString();
  const cluster = (id: string, name: string, extra: object) => ({
    id, name, region: "x", driver: "local-process", mode: "byoc", harnesses: [], status: "online", connectedAt: now, lastSeenAt: now, ...extra,
  });
  let eastProviders: string[] = [];
  await page.addInitScript(() => localStorage.removeItem("yaaf.setup.dismissed"));
  await page.route((url) => url.pathname === "/v1/runs", (route) => route.fulfill({ json: { runs: [], total: 0 } }));
  await page.route((url) => url.pathname === "/v1/workspace", async (route) => {
    if (route.request().method() !== "GET") {
      const body = route.request().postDataJSON() as Record<string, unknown>;
      Object.assign(workspace, body, body.name ? { nameConfirmed: true } : {});
    }
    await route.fulfill({ json: workspace });
  });
  await page.route((url) => url.pathname === "/v1/fleet/clusters", (route) =>
    route.fulfill({
      json: { clusters: [cluster("local", "Embedded Local Agent Plane", { mode: "embedded" }), cluster("east", "East", { providers: eastProviders })] },
    }),
  );

  await page.goto("/");
  await expect(page.getByTestId("setup-checklist").locator("li")).toHaveCount(6);
  const ids = await page.getByTestId("setup-checklist").locator("li").evaluateAll((els) => els.map((e) => e.getAttribute("data-testid")));
  expect(ids.slice(0, 3)).toEqual(["setup-step-org", "setup-step-cluster", "setup-step-model"]);

  // The starting name can be kept with one click.
  await expect(page.getByTestId("setup-org-save")).toHaveText("Keep this name");
  await page.getByTestId("setup-org-save").click();
  await expect(page.getByTestId("setup-step-org")).toHaveAttribute("data-done", "true");

  // Built-in is preselected. Another cluster doesn't get Studio's keys, so
  // the model step, done until now, asks for keys there.
  await expect(page.getByTestId("setup-step-model")).toHaveAttribute("data-done", "true");
  await expect(page.getByTestId("setup-cluster-select")).toHaveValue("local");
  await page.getByTestId("setup-cluster-select").selectOption("east");
  await page.getByTestId("setup-cluster-save").click();
  await expect(page.getByTestId("setup-step-cluster")).toHaveAttribute("data-done", "true");
  await expect(page.getByTestId("setup-step-model")).not.toHaveAttribute("data-done", "true");
  await expect(page.getByTestId("setup-step-model")).toContainText("East has no model keys");
  await expect(page.getByTestId("setup-cluster-keys")).toBeVisible();

  // New agents start on the chosen cluster, and the notice names it.
  await page.goto("/agents/new");
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.getByTestId("new-agent-cluster")).toHaveValue("east");
  await expect(page.getByTestId("provider-setup-notice")).toContainText("East has no key for Anthropic");

  // Once the cluster reports a key, the step completes.
  eastProviders = ["anthropic"];
  await page.goto("/");
  await expect(page.getByTestId("setup-step-model")).toHaveAttribute("data-done", "true");
});
