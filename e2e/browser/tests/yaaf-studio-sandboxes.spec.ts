import { expect, test } from "@playwright/test";
import { createAgent, deleteAgent, uniqueName } from "./studio-helpers";

const SHOTS = process.env.YAAF_SHOTS;

test("sandbox environments: create, use in an agent, change and delete", async ({ page, request }) => {
  const name = uniqueName("tools");
  await page.goto("/sandboxes");
  await expect(page.getByText("No sandbox environments")).toBeVisible();
  await page.getByTestId("new-sandbox-btn").click();
  await expect(page.getByTestId("sandbox-save")).toBeDisabled();
  await page.getByTestId("sandbox-name").fill(name);
  await page.getByTestId("sandbox-image").fill("python:3.12-slim");
  await page.getByTestId("sandbox-pip").fill("requests==2.32.5\n\npandas\n");
  await expect(page.getByTestId("sandbox-registry-hint")).toBeVisible();
  await page.getByLabel("Package registries").click();
  await expect(page.getByTestId("sandbox-registry-hint")).toBeHidden();
  await page.getByTestId("sandbox-script").fill("mkdir -p /env/data\necho ready > /env/data/status");
  await page.getByTestId("sandbox-cpu").fill("lots");
  await expect(page.getByTestId("sandbox-save")).toBeDisabled();
  await page.getByTestId("sandbox-cpu").fill("2");
  await page.getByTestId("sandbox-memory").fill("1.5");

  // The server's reason shows in the form, which keeps what was typed.
  await page.getByTestId("sandbox-hosts").fill("https://api.example.com/v1");
  await page.getByTestId("sandbox-save").click();
  await expect(page.getByTestId("sandbox-error")).toContainText("is not a host name");
  await page.getByTestId("sandbox-hosts").fill("api.example.com\n*.example.org");
  if (SHOTS) await page.screenshot({ animations: "disabled", path: `${SHOTS}/sandbox-form.png` });
  await page.getByTestId("sandbox-save").click();
  const row = page.getByTestId("sandbox-row");
  await expect(row).toHaveCount(1);
  await expect(row).toContainText("2 CPUs, 1.5 GB memory");
  await expect(row).toContainText("2 hosts and package registries");
  await expect(row).toContainText("No agents");

  const { sandboxEnvironments } = await (await request.get("/v1/sandbox-environments")).json();
  expect(sandboxEnvironments).toHaveLength(1);
  const saved = sandboxEnvironments[0];
  expect(saved).toMatchObject({
    name,
    image: "python:3.12-slim",
    packages: { pip: ["requests==2.32.5", "pandas"] },
    setupScript: "mkdir -p /env/data\necho ready > /env/data/status",
    resources: { cpu: 2, memoryMb: 1536 },
    network: { access: "limited", allowedHosts: ["api.example.com", "*.example.org"], packageRegistries: true },
  });

  // Choose it in an agent.
  const { id: agentId } = await createAgent(request, uniqueName("sandboxed"));
  await page.goto(`/agents/${agentId}/build`);
  // Workers in Python only run in yaaf's own image, and this environment has another.
  const harness = await page.getByTestId("harness-select").inputValue();
  await page.getByTestId("harness-select").selectOption("google-adk");
  await expect(page.getByTestId("sandbox-select").locator("option", { hasText: name })).toBeDisabled();
  await page.getByTestId("harness-select").selectOption("openai-agents-sdk");
  await page.getByTestId("sandbox-select").selectOption({ label: name });
  await page.getByTestId("harness-select").selectOption("pi");
  await expect(page.getByTestId("sandbox-select").locator("option:checked")).toHaveText(name);
  await page.getByTestId("harness-select").selectOption("demo");
  await expect(page.getByTestId("sandbox-select")).toHaveCount(0);
  await page.getByTestId("harness-select").selectOption(harness);
  await page.getByTestId("sandbox-select").selectOption({ label: name });
  if (SHOTS) await page.screenshot({ animations: "disabled", path: `${SHOTS}/sandbox-select.png` });
  await page.locator("#tool-web").click();
  await page.locator("#web-hosts").fill("docs.example.com\n\n *.example.org \n");
  if (SHOTS) await page.locator("#section-tools").screenshot({ animations: "disabled", path: `${SHOTS}/web-pages.png` });
  await page.getByTestId("save-version-btn").click();
  await expect(page.getByTestId("spec-field-changes")).toContainText("On (docs.example.com, *.example.org)");
  await page.getByTestId("publish-confirm").click();
  await expect.poll(async () => {
    const agent = await (await request.get(`/v1/agents/${agentId}`)).json();
    return agent.versions[String(agent.latestVersion)].runtime.sandboxEnvironment;
  }).toBe(saved.id);
  const agent = await (await request.get(`/v1/agents/${agentId}`)).json();
  expect(agent.versions[String(agent.latestVersion)].tools.builtIn.webFetch).toEqual({ enabled: true, allowedHosts: ["docs.example.com", "*.example.org"] });

  // While the agent uses it, it can't be deleted.
  await page.goto("/sandboxes");
  await expect(row.getByRole("link")).toHaveCount(1);
  if (SHOTS) await page.screenshot({ animations: "disabled", path: `${SHOTS}/sandboxes.png` });
  await page.getByTestId("sandbox-delete").click();
  await expect(page.getByTestId("sandbox-delete-confirm")).toBeDisabled();
  await page.getByRole("button", { name: "Cancel" }).click();

  // This server runs agents as processes, which can't have an environment.
  const run = await (await request.post(`/v1/agents/${agentId}/runs`, { data: { prompt: "hello" } })).json();
  await expect.poll(async () => (await (await request.get(`/v1/runs/${run.id}`)).json()).error ?? "").toContain("needs the docker, kubernetes or gke-gvisor driver");

  await page.getByTestId("sandbox-rebuild").click();
  await expect(page.getByTestId("toast").getByText("The next run sets it up again")).toBeVisible();
  await row.getByRole("button", { name, exact: true }).click();
  await expect(page.getByTestId("sandbox-pip")).toHaveValue("requests==2.32.5\npandas");
  await page.getByTestId("sandbox-access-open").click();
  await expect(page.getByTestId("sandbox-hosts")).toBeHidden();
  await page.getByTestId("sandbox-save").click();
  await expect(row).toContainText("Any public host");
  expect((await (await request.get(`/v1/sandbox-environments/${saved.id}`)).json()).revision).toBe(1);

  await deleteAgent(request, agentId);
  await page.reload();
  await expect(row).toContainText("No agents");
  await page.getByTestId("sandbox-delete").click();
  await page.getByTestId("sandbox-delete-confirm").click();
  await expect(page.getByText("No sandbox environments")).toBeVisible();
});
