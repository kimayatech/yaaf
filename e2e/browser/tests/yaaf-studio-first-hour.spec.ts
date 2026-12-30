import { expect, test, type Page } from "@playwright/test";
import { createAgent, deleteAgent, uniqueName } from "./studio-helpers";

/** A fresh install: no provider has a key, so only keyless harnesses are ready. */
async function withoutModelKeys(page: Page) {
  await page.route(
    (url) => url.pathname === "/v1/models",
    async (route) => {
      const upstream = await route.fetch();
      const body = (await upstream.json()) as { harnesses: Array<{ harness: string; ready: boolean; keyless?: boolean }> };
      for (const h of body.harnesses) {
        if (!h.keyless) h.ready = false;
      }
      await route.fulfill({ status: 200, json: body });
    },
  );
}

async function agentIdFromUrl(page: Page): Promise<string> {
  await page.waitForURL(/\/agents\/agt_[^/]+\/build/);
  return page.url().match(/agents\/(agt_[^/]+)/)![1];
}

test("a new engineer gets from Home to a first reply without a model key", async ({ page, request }) => {
  await withoutModelKeys(page);
  await page.addInitScript(() => localStorage.removeItem("yaaf.setup.dismissed"));
  await page.route((url) => url.pathname === "/v1/runs", (route) => route.fulfill({ json: { runs: [], total: 0 } }));
  let agentId: string | undefined;
  try {
    // Home as a new workspace sees it: the shared server's agents are left out.
    const noAgents = (url: URL) => url.pathname === "/v1/agents";
    await page.route(noAgents, (route) => (route.request().method() === "GET" ? route.fulfill({ json: { agents: [] } }) : route.continue()));
    await page.goto("/");
    await expect(page.getByTestId("setup-checklist").locator("li")).toHaveCount(8);
    await page.getByTestId("setup-new-agent").click();
    await page.unroute(noAgents);
    await page.getByTestId("new-agent-template-support").click();
    await page.getByRole("button", { name: "Continue" }).click();

    // A display name as people write one, with a capital and a space.
    await page.getByTestId("new-agent-name").fill("Billing helper");
    await expect(page.getByText("Use lowercase letters")).toHaveCount(0);
    // No key anywhere, so the wizard starts on the demo harness and says why.
    await expect(page.locator("#new-agent-harness")).toHaveValue("demo");
    await expect(page.getByTestId("new-agent-demo-note")).toBeVisible();
    await expect(page.getByTestId("provider-setup-notice")).toHaveCount(0);

    await page.getByRole("button", { name: "Continue" }).click();
    await page.getByRole("button", { name: "Continue" }).click();
    await page.getByRole("button", { name: "Continue" }).click();
    await page.getByTestId("create-agent-confirm").click();
    agentId = await agentIdFromUrl(page);

    const rec = await (await request.get(`/v1/agents/${agentId}`)).json();
    const spec = rec.versions[String(rec.latestVersion)];
    expect(spec.metadata.name).toBe("Billing helper");
    expect(spec.runtime.harness).toBe("demo");
    expect(spec.instructions.system).toContain("You are Billing helper.");

    await page.goto(`/agents/${agentId}/test`);
    await page.getByTestId("chat-input").fill("Hello there");
    await page.getByTestId("chat-send-btn").click();
    await expect(page.getByTestId("chat-messages")).toContainText('You said: "Hello there"');
  } finally {
    await deleteAgent(request, agentId);
  }
});

test("a harness picked by hand is kept when no key is saved", async ({ page }) => {
  await withoutModelKeys(page);
  await page.goto("/agents/new");
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.locator("#new-agent-harness")).toHaveValue("demo");
  await page.locator("#new-agent-harness").selectOption("openai-agents-sdk");
  await expect(page.locator("#new-agent-harness")).toHaveValue("openai-agents-sdk");
  await expect(page.getByTestId("new-agent-demo-note")).toHaveCount(0);
  // The notice still warns, as before.
  await expect(page.getByTestId("provider-setup-notice")).toBeVisible();
});

test("with a key for another provider only, the wizard starts on that provider's harness", async ({ page }) => {
  await page.route(
    (url) => url.pathname === "/v1/models",
    async (route) => {
      const upstream = await route.fetch();
      const body = (await upstream.json()) as { harnesses: Array<{ harness: string; ready: boolean; keyless?: boolean }> };
      for (const h of body.harnesses) {
        if (!h.keyless) h.ready = h.harness === "openai-agents-sdk";
      }
      await route.fulfill({ status: 200, json: body });
    },
  );
  await page.goto("/agents/new");
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.locator("#new-agent-harness")).toHaveValue("openai-agents-sdk");
  await expect(page.locator("#new-agent-harness option:checked")).not.toContainText("no API key");
  await expect(page.getByTestId("new-agent-demo-note")).toHaveCount(0);
  await expect(page.getByTestId("provider-setup-notice")).toHaveCount(0);
});

test("a direct visit keeps the workspace's harness and model when that harness has a key", async ({ page }) => {
  await page.route(
    (url) => url.pathname === "/v1/models",
    async (route) => {
      const body = (await (await route.fetch()).json()) as { harnesses: Array<{ harness: string; ready: boolean; keyless?: boolean }> };
      for (const h of body.harnesses) {
        if (!h.keyless) h.ready = h.harness !== "claude-agent-sdk";
      }
      await route.fulfill({ status: 200, json: body });
    },
  );
  await page.route(
    (url) => url.pathname === "/v1/workspace",
    async (route) => {
      if (route.request().method() !== "GET") return route.continue();
      const ws = (await (await route.fetch()).json()) as Record<string, unknown>;
      await route.fulfill({ status: 200, json: { ...ws, defaultHarness: "google-adk", defaultModel: "gemini-3.1-pro-preview" } });
    },
  );
  // The workspace and the model list can arrive in either order, so try a few loads.
  for (let i = 0; i < 5; i++) {
    await page.goto("/agents/new");
    await page.getByRole("button", { name: "Continue" }).click();
    await expect(page.locator("#new-agent-harness")).toHaveValue("google-adk");
    await page.waitForTimeout(300);
    await expect(page.locator("#new-agent-harness")).toHaveValue("google-adk");
    const model = () =>
      page.locator("#new-agent-model").evaluate((el) => (el as HTMLInputElement).value || el.getAttribute("data-value") || el.textContent);
    await expect.poll(model).toContain("gemini-3.1-pro-preview");
  }
});

test("the workspace's harness applies even when the list of harnesses fails to load", async ({ page }) => {
  await page.route((url) => url.pathname === "/v1/models", (route) => route.fulfill({ status: 500, json: { error: "down" } }));
  await page.route(
    (url) => url.pathname === "/v1/workspace",
    async (route) => {
      if (route.request().method() !== "GET") return route.continue();
      const ws = (await (await route.fetch()).json()) as Record<string, unknown>;
      await route.fulfill({ status: 200, json: { ...ws, defaultHarness: "google-adk", defaultModel: "gemini-3.1-pro-preview" } });
    },
  );
  await page.goto("/agents/new");
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.locator("#new-agent-harness")).toHaveValue("google-adk");
});

test("a key that turns up after the page opened moves the agent off the demo harness", async ({ page }) => {
  let keySaved = false;
  await page.clock.install();
  await page.route(
    (url) => url.pathname === "/v1/models",
    async (route) => {
      const body = (await (await route.fetch()).json()) as { harnesses: Array<{ harness: string; ready: boolean; keyless?: boolean }> };
      for (const h of body.harnesses) {
        if (!h.keyless) h.ready = keySaved && h.harness === "claude-agent-sdk";
      }
      await route.fulfill({ status: 200, json: body });
    },
  );
  await page.goto("/agents/new");
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.locator("#new-agent-harness")).toHaveValue("demo");
  await expect(page.getByTestId("new-agent-demo-note")).toBeVisible();

  // The list the page opened with is old by now, and looking at the tab again reads it anew.
  keySaved = true;
  const fresh = page.waitForResponse((r) => new URL(r.url()).pathname === "/v1/models");
  await page.clock.fastForward(60_000);
  await page.evaluate(() => {
    window.dispatchEvent(new Event("visibilitychange"));
  });
  await fresh;
  await expect(page.locator("#new-agent-harness")).toHaveValue("claude-agent-sdk");
  await expect(page.getByTestId("new-agent-demo-note")).toHaveCount(0);
  await expect(page.getByTestId("provider-setup-notice")).toHaveCount(0);
});

test("the demo start is undone when the agent moves to a cluster with its own keys", async ({ page }) => {
  await withoutModelKeys(page);
  const now = new Date().toISOString();
  const cluster = (id: string, name: string, extra: object) => ({
    id, name, region: "x", driver: "local-process", mode: "byoc", harnesses: [], status: "online", connectedAt: now, lastSeenAt: now, ...extra,
  });
  await page.route((url) => url.pathname === "/v1/fleet/clusters", (route) =>
    route.fulfill({
      json: { clusters: [cluster("local", "Embedded Local Agent Plane", { mode: "embedded" }), cluster("east", "East", { providers: ["anthropic"] })] },
    }),
  );
  await page.goto("/agents/new");
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.locator("#new-agent-harness")).toHaveValue("demo");
  await expect(page.getByTestId("new-agent-demo-note")).toBeVisible();
  await page.getByTestId("new-agent-cluster").selectOption("east");
  await expect(page.locator("#new-agent-harness")).toHaveValue("claude-agent-sdk");
  await expect(page.getByTestId("new-agent-demo-note")).toHaveCount(0);
  await expect(page.getByTestId("provider-setup-notice")).toHaveCount(0);
  // Back on the built-in cluster, which has no key, it is the demo harness again.
  await page.getByTestId("new-agent-cluster").selectOption("local");
  await expect(page.locator("#new-agent-harness")).toHaveValue("demo");
});

test("with a key saved the wizard keeps the workspace's harness", async ({ page }) => {
  // Every provider ready, whatever the shared server has, and checked only once the list is in.
  await page.route(
    (url) => url.pathname === "/v1/models",
    async (route) => {
      const upstream = await route.fetch();
      const body = (await upstream.json()) as { harnesses: Array<{ ready: boolean }> };
      for (const h of body.harnesses) h.ready = true;
      await route.fulfill({ status: 200, json: body });
    },
  );
  const models = page.waitForResponse((r) => new URL(r.url()).pathname === "/v1/models");
  await page.goto("/agents/new");
  await models;
  await page.getByRole("button", { name: "Continue" }).click();
  // A harness with a key shows no "(no API key)" beside its name once the list has loaded.
  await expect(page.locator("#new-agent-harness option:checked")).not.toContainText("no API key");
  await page.waitForTimeout(300);
  await expect(page.locator("#new-agent-harness")).not.toHaveValue("demo");
  await expect(page.getByTestId("new-agent-demo-note")).toHaveCount(0);
});

test("a name over the limit is refused with a reason", async ({ page }) => {
  await page.goto("/agents/new");
  await page.getByRole("button", { name: "Continue" }).click();
  await page.getByTestId("new-agent-name").fill("x".repeat(81));
  await expect(page.getByText("Use at most 80 characters.")).toBeVisible();
  await expect(page.getByRole("button", { name: "Continue" })).toBeDisabled();
  await page.getByTestId("new-agent-name").fill("   ");
  await expect(page.getByRole("button", { name: "Continue" })).toBeDisabled();
});

test("the MCP servers step offers a way to connect one when the workspace has none", async ({ page }) => {
  await page.route((url) => url.pathname === "/v1/mcp-servers", (route) => route.fulfill({ json: { servers: [] } }));
  await page.goto("/agents/new");
  await page.getByRole("button", { name: "Continue" }).click();
  await page.getByTestId("new-agent-name").fill("Tool finder");
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.getByTestId("new-agent-mcp-empty")).toContainText("no MCP servers yet");
  const link = page.getByTestId("new-agent-connect-mcp");
  await expect(link).toHaveAttribute("href", "/integrations/mcp/new");
  const popup = page.waitForEvent("popup");
  await link.click();
  const opened = await popup;
  await expect(opened).toHaveURL(/\/integrations\/mcp\/new/);
  await opened.close();
});

test("the embed snippet uses dev until a version is in prod", async ({ page, request }) => {
  const agent = await createAgent(request, uniqueName("e2e-embed-env"), { harness: "demo", model: "demo" });
  try {
    await page.goto("/developers?tab=embed");
    await page.getByTestId("embed-agent-select").selectOption(agent.id);
    await expect(page.getByTestId("embed-no-prod")).toBeVisible();
    await expect(page.getByTestId("embed-server-snippet")).toContainText('environment: "dev"');
    await expect(page.getByTestId("embed-open-deploy")).toHaveAttribute("href", `/agents/${agent.id}/deploy`);

    // The snippet's own request works as written: a dev token, a thread and a reply.
    const token = (await (await request.post("/v1/auth/end-user-token", { data: { endUserId: "embed-user", agentIds: [agent.id], environment: "dev" } })).json()).token;
    const auth = { Authorization: `Bearer ${token}` };
    const thread = await (await request.post("/v1/threads", { headers: auth, data: { agentId: agent.id } })).json();
    const sent = await request.post(`/v1/threads/${thread.id}/messages`, { headers: auth, data: { content: "hi" } });
    expect(sent.status()).toBe(202);

    const promoted = await request.post(`/v1/agents/${agent.id}/promote`, { data: { environment: "prod", version: 1, note: "first" } });
    expect(promoted.ok()).toBeTruthy();
    await page.reload();
    await page.getByTestId("embed-agent-select").selectOption(agent.id);
    await expect(page.getByTestId("embed-server-snippet")).toContainText('environment: "prod"');
    await expect(page.getByTestId("embed-no-prod")).toHaveCount(0);
  } finally {
    await deleteAgent(request, agent.id);
  }
});

test("the Build tab offers no fallback harness, and the trace count matches the list", async ({ page, request }) => {
  const agent = await createAgent(request, uniqueName("e2e-trace-count"), { harness: "demo", model: "demo" });
  try {
    await page.goto(`/agents/${agent.id}/build`);
    await expect(page.locator("#harness-select, #section-model select").first()).toBeVisible();
    await expect(page.getByText("Fallback harness")).toHaveCount(0);

    await page.goto(`/agents/${agent.id}/test`);
    await page.getByTestId("chat-input").fill("Count the events");
    await page.getByTestId("chat-send-btn").click();
    await expect(page.getByTestId("chat-messages")).toContainText('You said: "Count the events"');
    const inspector = page.getByTestId("trace-inspector");
    await expect(inspector).toContainText("run.completed");
    const listed = await inspector.locator("ol > li").count();
    expect(listed).toBeGreaterThan(0);
    await expect(page.getByTestId("tab-trace")).toHaveText(new RegExp(`Trace\\s*${listed}$`));
  } finally {
    await deleteAgent(request, agent.id);
  }
});

test("the Deploy tab explains an empty history while v1 is on dev", async ({ page, request }) => {
  const agent = await createAgent(request, uniqueName("e2e-deploy-empty"), { harness: "demo", model: "demo" });
  try {
    await page.goto(`/agents/${agent.id}/deploy`);
    await expect(page.getByText("No promotions yet")).toBeVisible();
    await expect(page.getByText("Publishing moves dev by itself.")).toBeVisible();
  } finally {
    await deleteAgent(request, agent.id);
  }
});

test("the checklist goes on to a tool, prod and the embed", async ({ page, request }) => {
  const agent = await createAgent(request, uniqueName("e2e-checklist"), { harness: "demo", model: "demo" });
  const run = (extra: object) => ({
    id: "run_x", threadId: "thr_x", agentId: agent.id, harness: "demo", model: "demo", status: "completed",
    inputTokens: 0, outputTokens: 0, costUsd: 0, durationMs: 1, createdAt: new Date().toISOString(), updatedAt: new Date().toISOString(), ...extra,
  });
  let runs: object[] = [run({})];
  try {
    await page.addInitScript(() => localStorage.removeItem("yaaf.setup.dismissed"));
    await page.route((url) => url.pathname === "/v1/runs", (route) => route.fulfill({ json: { runs, total: runs.length } }));
    // Only this agent, so the shared server's other agents don't tick steps.
    await page.route(
      (url) => url.pathname === "/v1/agents",
      async (route) => {
        if (route.request().method() !== "GET") return route.continue();
        const fresh = await (await request.get(`/v1/agents/${agent.id}`)).json();
        await route.fulfill({ json: { agents: [fresh] } });
      },
    );
    await page.goto("/");
    const done = (id: string) => expect(page.getByTestId(`setup-step-${id}`)).toHaveAttribute("data-done", "true");
    const open = (id: string) => expect(page.getByTestId(`setup-step-${id}`)).not.toHaveAttribute("data-done", "true");
    await done("reply");
    await open("tool");
    await open("promote");
    await open("embed");
    await expect(page.getByTestId("setup-add-tool")).toHaveAttribute("href", new RegExp(`/agents/${agent.id}/build#section-tools$`));
    await expect(page.getByTestId("setup-open-deploy")).toHaveAttribute("href", `/agents/${agent.id}/deploy`);

    // A run from Studio's playground names no environment, so it isn't an embed.
    runs = [run({ endUserId: "someone" })];
    await page.reload();
    await open("embed");
    // Nor are evals, tests from an AI app, Slack or Teams, which name users of their own.
    runs = [
      run({ endUserId: "eval:ev_1:0", environment: "dev", isEval: true }),
      run({ endUserId: "someone", environment: "dev", isEval: true }),
      run({ endUserId: "studio-user:alice", environment: "dev" }),
      run({ endUserId: "studio-user", environment: "dev" }),
      run({ endUserId: "slack:U123", environment: "prod" }),
      run({ endUserId: "teams:29:abc", environment: "prod" }),
      run({ endUserId: "scheduler:sch_1", environment: "dev" }),
    ];
    await page.reload();
    await done("reply");
    await open("embed");
    runs = [run({ endUserId: "someone", environment: "dev" })];
    await page.reload();
    await done("embed");

    // "Add a tool" lands on the Tools section of the Build tab.
    await page.getByTestId("setup-add-tool").click();
    await expect(page.locator("#section-tools")).toBeInViewport();
    await page.goto("/");

    // Once a version is in prod the card has done its job and leaves Home.
    const promoted = await request.post(`/v1/agents/${agent.id}/promote`, { data: { environment: "prod", version: 1, note: "first" } });
    expect(promoted.ok()).toBeTruthy();
    await page.reload();
    await expect(page.getByTestId("stat-agents")).toBeVisible();
    await expect(page.getByTestId("setup-checklist")).toHaveCount(0);
  } finally {
    await deleteAgent(request, agent.id);
  }
});

test("an agent can be created from the Basics step", async ({ page, request }) => {
  let agentId: string | undefined;
  try {
    await page.goto("/agents/new");
    // The first step has only Continue: an agent needs a name first.
    await expect(page.getByTestId("create-agent-quick")).toHaveCount(0);
    await page.getByRole("button", { name: "Continue" }).click();
    await expect(page.getByTestId("create-agent-quick")).toBeDisabled();
    const name = uniqueName("Quick one");
    await page.getByTestId("new-agent-name").fill(name);
    await page.getByTestId("create-agent-quick").click();
    agentId = await agentIdFromUrl(page);
    await expect(page.getByRole("heading", { name })).toBeVisible();
    const rec = (await (await request.get(`/v1/agents/${agentId}`)).json()) as { versions: Record<string, { metadata: { name: string } }> };
    expect(rec.versions["1"].metadata.name).toBe(name);
  } finally {
    if (agentId) await deleteAgent(request, agentId);
  }
});

test("an MCP server can be added inside the wizard and the new agent gets it", async ({ page, request }) => {
  const servers = ((await (await request.get("/v1/mcp-servers")).json()) as { servers: { id: string; name: string; url: string }[] }).servers;
  const simUrl = servers.find((s) => s.name === "github")!.url;
  const serverName = uniqueName("orders").toLowerCase().replace(/[^a-z0-9]+/g, "-");
  let agentId: string | undefined;
  try {
    await page.goto("/agents/new");
    await page.getByRole("button", { name: "Continue" }).click();
    const name = uniqueName("Orders helper");
    await page.getByTestId("new-agent-name").fill(name);
    await page.getByRole("button", { name: "Continue" }).click();
    await page.getByTestId("new-agent-add-mcp").click();

    // A server that doesn't answer is reported and not saved.
    await page.getByTestId("new-agent-mcp-name").fill(serverName);
    await page.getByTestId("new-agent-mcp-url").fill("http://127.0.0.1:9/mcp");
    await page.getByTestId("new-agent-mcp-add").click();
    await expect(page.getByTestId("new-agent-mcp-error")).toContainText("Couldn't reach the server");
    const after = ((await (await request.get("/v1/mcp-servers")).json()) as { servers: { name: string }[] }).servers;
    expect(after.some((s) => s.name === serverName)).toBe(false);

    // Enter in the form adds the server and leaves the wizard on this step.
    await page.getByTestId("new-agent-mcp-url").fill(simUrl);
    await page.getByTestId("new-agent-mcp-url").press("Enter");
    await expect(page.getByTestId(`new-agent-mcp-${serverName}`)).toBeChecked();
    await expect(page.getByTestId("new-agent-add-mcp-form")).toHaveCount(0);
    await expect(page.getByTestId("new-agent-mcp-section")).toBeVisible();

    await page.getByTestId("create-agent-quick").click();
    agentId = await agentIdFromUrl(page);
    const rec = (await (await request.get(`/v1/agents/${agentId}`)).json()) as {
      versions: Record<string, { tools: { mcpServers?: { name: string; url: string }[] } }>;
    };
    expect(rec.versions["1"].tools.mcpServers?.map((s) => s.name)).toContain(serverName);
    // Opt-in for the workspace, and granted to this agent only.
    await expect
      .poll(async () => {
        const list = ((await (await request.get("/v1/mcp-servers")).json()) as {
          servers: { name: string; accessMode: string; allowedAgentIds?: string[]; discoveredTools?: unknown[] }[];
        }).servers;
        const s = list.find((x) => x.name === serverName);
        return s && [s.accessMode, s.allowedAgentIds, s.discoveredTools?.length];
      })
      .toEqual(["opt-in", [agentId], 2]);
  } finally {
    if (agentId) await deleteAgent(request, agentId);
    const list = ((await (await request.get("/v1/mcp-servers")).json()) as { servers: { id: string; name: string }[] }).servers;
    for (const s of list.filter((x) => x.name === serverName)) await request.delete(`/v1/mcp-servers/${s.id}`);
  }
});

test("the add-a-server form does not save by accident", async ({ page }) => {
  const posts: string[] = [];
  let release = () => {};
  const held = new Promise<void>((r) => (release = r));
  await page.route(
    (u) => u.pathname === "/v1/mcp-servers/test",
    async (route) => {
      posts.push("test");
      await held;
      await route.fulfill({ json: { ok: true, latencyMs: 1, tools: [] } });
    },
  );
  await page.route(
    (u) => u.pathname === "/v1/mcp-servers",
    async (route) => {
      if (route.request().method() !== "POST") return route.continue();
      posts.push("save");
      await route.fulfill({ status: 400, json: { error: 'an MCP server named "orders" already exists' } });
    },
  );
  await page.goto("/agents/new");
  await page.getByRole("button", { name: "Continue" }).click();
  await page.getByTestId("new-agent-name").fill("Careful");
  await page.getByRole("button", { name: "Continue" }).click();
  await page.getByTestId("new-agent-add-mcp").click();
  await page.getByTestId("new-agent-mcp-name").fill("orders");
  await page.getByTestId("new-agent-mcp-url").fill("https://api.example.com/mcp");

  // A server that is typed in but not added holds the agent back, and says why.
  await expect(page.getByTestId("new-agent-mcp-pending")).toBeVisible();
  await expect(page.getByTestId("create-agent-quick")).toBeDisabled();
  // Neither the step list nor Back leaves the step, which would close the form and drop the server.
  await page.getByTestId("wizard-step-review").click();
  await expect(page.getByTestId("new-agent-mcp-pending")).toBeVisible();
  await page.getByTestId("wizard-back").click();
  await expect(page.getByTestId("new-agent-mcp-url")).toHaveValue("https://api.example.com/mcp");
  await expect(page.getByTestId("create-agent-quick")).toBeDisabled();

  // Enter on Cancel cancels: only the two fields add the server.
  await page.getByTestId("new-agent-add-mcp-form").getByRole("button", { name: "Cancel" }).press("Enter");
  await expect(page.getByTestId("new-agent-add-mcp-form")).toHaveCount(0);
  expect(posts).toEqual([]);

  // While the server is being tested the agent can't be created without it.
  await page.getByTestId("new-agent-add-mcp").click();
  await page.getByTestId("new-agent-mcp-add").click();
  await expect.poll(() => posts).toEqual(["test"]);
  await expect(page.getByTestId("create-agent-quick")).toBeDisabled();
  await expect(page.getByTestId("wizard-next")).toBeDisabled();
  release();

  // A server that answered but could not be saved is not called unreachable.
  await expect(page.getByTestId("new-agent-mcp-error")).toContainText("Couldn't save the server");
  await expect(page.getByTestId("new-agent-mcp-error")).toContainText("already exists");
  await page.getByTestId("new-agent-add-mcp-form").getByRole("button", { name: "Cancel" }).click();
  await expect(page.getByTestId("create-agent-quick")).toBeEnabled();
});

test("someone who is not an admin is not offered the form to add a server", async ({ page }) => {
  await page.route(
    (u) => u.pathname === "/v1/me",
    async (route) => {
      const me = (await (await route.fetch()).json()) as { principal: { role: string } };
      me.principal.role = "developer";
      await route.fulfill({ status: 200, json: me });
    },
  );
  await page.goto("/agents/new");
  await page.getByRole("button", { name: "Continue" }).click();
  await page.getByTestId("new-agent-name").fill("No admin");
  await page.getByRole("button", { name: "Continue" }).click();
  await expect(page.getByTestId("new-agent-mcp-section")).toBeVisible();
  await expect(page.getByTestId("new-agent-add-mcp")).toHaveCount(0);
  await expect(page.getByTestId("create-agent-quick")).toBeEnabled();
});
