import { expect, test } from "@playwright/test";
import { createAgent, deleteAgent, uniqueName } from "./studio-helpers";

test("MCP discovery, workspace tool governance (block/warn/approve), simulator, secrets, and agent policies", async ({
  page,
  request,
}) => {
  const agent = await createAgent(request, uniqueName("e2e-gov"));
  try {
    await page.goto("/integrations?tab=mcp");
    await expect(page.getByTestId("mcp-server-card-github")).toBeVisible();

    // 1. Live tool discovery against the seeded GitHub MCP simulator.
    await page.getByTestId("discover-mcp-github").click();
    const discovered = page.getByTestId("discovered-tools-github");
    await expect(discovered).toBeVisible();
    await expect(discovered).toContainText("github:list_repos");
    await expect(discovered).toContainText("github:create_issue");

    // 2. Add an encrypted workspace secret (write-only).
    await page.getByTestId("integrations-tab-secrets").click();
    await page.getByTestId("add-secret-btn").click();
    await page.getByTestId("secret-name-input").fill("billing-api-key");
    await page.getByTestId("secret-value-input").fill("sk_live_never_shown_in_ui");
    await page.getByTestId("save-secret-btn").click();
    await expect(page.getByTestId("secrets-list")).toContainText("billing-api-key");
    await expect(page.getByTestId("secrets-list")).not.toContainText("sk_live_never_shown_in_ui");

    // 3. Configure workspace-level block & warn pattern rules and verify in Policy Simulator.
    await page.getByTestId("integrations-tab-governance").click();
    await page.getByTestId("ws-policy-rule-pattern").fill("*:delete_*");
    await page.getByTestId("ws-policy-rule-action").selectOption("block");
    await page.getByTestId("ws-policy-rule-reason").fill("Destructive calls forbidden");
    await page.getByTestId("ws-policy-add-rule-btn").click();

    await page.getByTestId("ws-policy-rule-pattern").fill("github:list_*");
    await page.getByTestId("ws-policy-rule-action").selectOption("warn");
    await page.getByTestId("ws-policy-rule-reason").fill("Audit GitHub reads");
    await page.getByTestId("ws-policy-add-rule-btn").click();

    // A rule for one command of the shell. Its field only shows for the shell.
    await expect(page.getByTestId("ws-policy-rule-command")).toHaveCount(0);
    await page.getByTestId("ws-policy-rule-pattern").fill("workspace:bash");
    await page.getByTestId("ws-policy-rule-command").fill("git push");
    await page.getByTestId("ws-policy-rule-action").selectOption("block");
    await page.getByTestId("ws-policy-add-rule-btn").click();
    await expect(page.getByLabel("Command for rule 3")).toHaveValue("git push");

    await page.getByTestId("save-governance-btn").click();
    await expect(page.getByTestId("save-governance-btn")).toBeDisabled();

    // Simulate a blocked tool and a warned tool.
    await page.getByTestId("sim-tool-input").fill("github:delete_repo");
    await page.getByTestId("sim-run-btn").click();
    await expect(page.getByTestId("sim-result")).toContainText("Block");
    await expect(page.getByTestId("sim-result")).toContainText("Destructive calls forbidden");

    await page.getByTestId("sim-tool-input").fill("github:list_repos");
    await page.getByTestId("sim-run-btn").click();
    await expect(page.getByTestId("sim-result")).toContainText("Warn");

    await page.getByTestId("sim-tool-input").fill("workspace:bash");
    await page.getByTestId("sim-command-input").fill("npm test && git push --force");
    await page.getByTestId("sim-run-btn").click();
    await expect(page.getByTestId("sim-result")).toContainText('Blocked by workspace rule "git push"');
    await page.getByTestId("sim-command-input").fill("npm test");
    await page.getByTestId("sim-run-btn").click();
    await expect(page.getByTestId("sim-result")).toContainText("Allow");

    // 4. Open Agent Build tab: verify inherited workspace policies, attach catalog MCP server, and add agent policy rule.
    await page.goto(`/agents/${agent.id}/build`);
    await expect(page.getByTestId("inherited-ws-policies")).toContainText("*:delete_*");
    await page.getByTestId("attach-catalog-mcp-select").selectOption("mcp_github_sim");
    await expect(page.getByTestId("mcp-servers")).toContainText("github");

    await page.getByTestId("agent-policy-rule-pattern").fill("workspace:bash");
    await page.getByTestId("agent-policy-rule-action").selectOption("approve");
    await page.getByTestId("agent-policy-rule-reason").fill("Approve shell commands");
    await page.getByTestId("agent-policy-add-rule-btn").click();
    await expect(page.getByTestId("agent-policy-rules-list").locator("input").first()).toHaveValue("workspace:bash");
  } finally {
    // Reset workspace governance rules so other tests start clean.
    await request
      .put("/v1/governance/tool-policies", {
        data: { allowCustomMcpServers: true, defaultAction: "allow", rules: [] },
      })
      .catch(() => undefined);
    await request.delete("/v1/secrets/billing-api-key").catch(() => undefined);
    await deleteAgent(request, agent.id);
  }
});

test("Fleet UI deploys a cluster via Control Plane, shows logs & token, drains, and removes it", async ({ page }) => {
  await page.goto("/fleet");
  await page.getByTestId("deploy-cluster-btn").click();
  await expect(page.getByTestId("deploy-cluster-dialog")).toBeVisible();

  // Deploy GKE+gVisor in Control-Plane-Executed mode (dry-run preflight).
  const clusterName = `gke-e2e-${Date.now().toString(36)}`;
  await page.getByTestId("deploy-target-select").selectOption("gke-gvisor");
  await page.getByTestId("deploy-cluster-name").fill(clusterName);
  await page.getByTestId("deploy-cluster-region").fill("us-central1");
  await page
    .getByTestId("deploy-kubeconfig-input")
    .fill("apiVersion: v1\nkind: Config\nclusters: [{name: demo, cluster: {server: https://k8s.example.com:6443}}]\n");
  await page.locator("#deploy-dry-run").click();
  await page.getByTestId("submit-deploy-cluster-btn").click();

  await expect(page.getByTestId("deploy-cluster-result")).toBeVisible();
  await expect(page.getByTestId("cluster-join-token")).toContainText("yaaf_cls_");
  await expect(page.getByTestId("deployment-logs")).toContainText("[dry-run] Preflight checks passed");

  await page.getByTestId("deploy-done-btn").click();
  await expect(page.getByTestId(`cluster-card-${clusterName}`)).toBeVisible();
  await expect(page.getByTestId("fleet-deployments")).toContainText(clusterName);

  // Navigate to Cluster Detail -> Drain -> Remove.
  await page.getByTestId(`cluster-card-${clusterName}`).getByTestId("cluster-link").click();
  await expect(page).toHaveURL(new RegExp(`/fleet/${clusterName}$`));

  await page.getByTestId("drain-cluster-btn").click();
  await expect(page.getByTestId("drain-cluster-btn")).toContainText("Resume traffic");

  await page.getByTestId("delete-cluster-btn").click();
  await page.getByTestId("confirm-delete-cluster-btn").click();
  await expect(page).toHaveURL(/\/fleet$/);
  await expect(page.getByTestId(`cluster-card-${clusterName}`)).toHaveCount(0);
});

test("Fleet deploys to Vertex AI Agent Engine: setup steps, a run on the engine, removal", async ({ page, request }) => {
  await page.goto("/fleet");
  await page.getByTestId("deploy-cluster-btn").click();
  await page.getByTestId("deploy-target-select").selectOption("vertex-agent-engine");

  // The setup commands follow the form, and name the account in a pasted key.
  const grant = page.getByTestId("vertex-grant-command");
  await expect(grant).toContainText("CONTROL_PLANE_SERVICE_ACCOUNT");
  await page.getByTestId("deploy-project-id").fill("my-proj");
  await expect(grant).toContainText("add-iam-policy-binding my-proj");
  await page
    .getByTestId("deploy-cloud-credentials")
    .fill('{"type":"service_account","client_email":"yaaf-cp@my-proj.iam.gserviceaccount.com"}');
  await expect(grant).toContainText("serviceAccount:yaaf-cp@my-proj.iam.gserviceaccount.com");
  await page.getByTestId("deploy-cloud-credentials").fill("");
  await expect(page.getByTestId("vertex-setup")).toContainText("yaaf-agents@my-proj.iam.gserviceaccount.com");
  await expect(page.getByTestId("vertex-callback-url")).toContainText("/v1/worker-proxy");

  const id = `vertex-${Date.now().toString(36)}`;
  await page.getByTestId("deploy-cluster-name").fill(id);
  await expect(page.getByTestId("submit-deploy-cluster-btn")).toBeDisabled();
  await page.getByTestId("deploy-engine-image").fill("us-central1-docker.pkg.dev/my-proj/yaaf/yaaf-agent-engine:1");
  await page.getByTestId("submit-deploy-cluster-btn").click();
  await expect(page.getByTestId("deployment-logs")).toContainText("The engine answered");
  await page.getByTestId("deploy-done-btn").click();

  const agent = await createAgent(request, uniqueName("on-vertex"), { harness: "demo", model: "demo", clusterId: id });
  try {
    const thread = await (await request.post("/v1/threads", { data: { agentId: agent.id, endUserId: "alice" } })).json();
    const sent = await (await request.post(`/v1/threads/${thread.id}/messages`, { data: { content: "hello" } })).json();
    await expect
      .poll(async () => {
        const body = await (await request.get(`/v1/runs/${sent.runId}`)).json();
        return (body.run ?? body).status;
      })
      .toBe("completed");
  } finally {
    await deleteAgent(request, agent.id);
  }

  await page.getByTestId(`cluster-card-${id}`).getByTestId("cluster-link").click();
  await page.getByTestId("delete-cluster-btn").click();
  await expect(page.getByRole("dialog")).toContainText("deletes its engine");
  await page.getByTestId("confirm-delete-cluster-btn").click();
  await expect(page).toHaveURL(/\/fleet$/);
  await expect(page.getByTestId(`cluster-card-${id}`)).toHaveCount(0);
});

test("New agent wizard supports opt-in MCP access and tool policies at creation", async ({ page, request }) => {
  await page.goto("/agents");
  await page.getByTestId("new-agent-btn").click();

  const agentName = `optin-agent-${Date.now().toString(36)}`;
  await page.getByTestId("wizard-next").click();
  await page.getByTestId("new-agent-name").fill(agentName);
  await page.getByTestId("wizard-next").click();

  // MCP server access is opt-in (unchecked by default).
  const ghCheck = page.getByTestId("new-agent-mcp-github");
  await expect(ghCheck).toBeVisible();
  await expect(ghCheck).not.toBeChecked();
  await ghCheck.click();
  await expect(ghCheck).toBeChecked();
  await page.getByTestId("wizard-next").click();

  // Add a block policy rule directly during agent creation.
  await page.getByTestId("new-agent-policy-rule-pattern").fill("github:delete_*");
  await page.getByTestId("new-agent-policy-rule-action").selectOption("block");
  await page.getByTestId("new-agent-policy-rule-reason").fill("No deletions on creation");
  await page.getByTestId("new-agent-policy-add-rule-btn").click();
  await expect(page.getByTestId("new-agent-policy-rules-list").locator("input").first()).toHaveValue("github:delete_*");

  await page.getByTestId("wizard-next").click();
  await expect(page.getByTestId("new-agent-review")).toContainText("github");
  await page.getByTestId("create-agent-confirm").click();
  await expect(page).toHaveURL(/\/agents\/[^/]+\/build$/);

  const agentId = page.url().split("/agents/")[1].split("/")[0];
  try {
    // Verify opted-in MCP server & tool policy rule persisted onto the new agent.
    await expect(page.getByTestId("mcp-servers")).toContainText("github");
    await expect(page.getByTestId("agent-policy-rules-list").locator("input").first()).toHaveValue("github:delete_*");

    // Verify Integrations catalog shows the new agent was opted in (2 opted-in agents: ops-copilot + new agent).
    await page.goto("/integrations?tab=mcp");
    await expect(page.getByTestId("mcp-server-card-github")).toContainText("Opt-in · 2 agents");
  } finally {
    await deleteAgent(request, agentId);
    // Restore seeded opt-in list to just agt_ops_copilot.
    await request
      .put("/v1/mcp-servers/mcp_github_sim", { data: { accessMode: "opt-in", allowedAgentIds: ["agt_ops_copilot"] } })
      .catch(() => undefined);
  }
});

test("Model providers tab tests connectivity and stores encrypted Vault BYOK keys", async ({ page, request }) => {
  try {
    await page.goto("/integrations?tab=mcp");
    await page.getByTestId("integrations-tab-models").click();
    await expect(page.getByTestId("model-providers-panel")).toContainText("yaaf keeps your model keys out of the sandbox");

    // 1. Test live connectivity against Anthropic simulator.
    await page.getByTestId("test-model-provider-anthropic").click();
    await expect(page.getByTestId("model-provider-card-anthropic")).toContainText("Connected");
    await expect(page.getByTestId("model-provider-models-anthropic")).toContainText("claude-sonnet-4-6");

    // 2. Configure OpenAI with an encrypted Vault BYOK key and verify only masked prefix is displayed.
    await page.getByTestId("configure-model-provider-openai").click();
    await expect(page.getByTestId("model-provider-dialog")).toBeVisible();
    await page.getByTestId("mp-api-key-input").fill("sk-proj-e2e-secret-4242");
    await page.getByTestId("modal-test-model-provider").click();
    await expect(page.getByTestId("mp-test-result")).toContainText("Connected");
    await page.getByTestId("save-model-provider-btn").click();

    await expect(page.getByTestId("model-provider-card-openai")).toContainText("Key in vault");
    await expect(page.getByTestId("model-provider-card-openai")).toContainText("sk-pro…4242");
    await expect(page.getByTestId("model-provider-card-openai")).not.toContainText("sk-proj-e2e-secret-4242");
  } finally {
    await request.put("/v1/model-providers/openai", { data: { clearApiKey: true } }).catch(() => undefined);
  }
});
