import { expect, test } from "@playwright/test";
import { createAgent, deleteAgent, uniqueName } from "./studio-helpers";

const SHOTS = process.env.YAAF_SHOTS;

test("Git access: add, test, use in an agent, change and delete", async ({ page, request }) => {
  await page.goto("/integrations?tab=git");
  await expect(page.getByText("No Git access")).toBeVisible();
  await page.getByTestId("new-git-access-btn").click();
  await page.getByTestId("git-repositories").fill("https://github.com/Acme/*\n");
  await expect(page.getByTestId("git-push")).toHaveValue("yaaf/*");
  await page.getByTestId("git-app-id").fill("12345");
  await expect(page.getByTestId("git-access-save")).toBeDisabled();
  await page.getByTestId("git-private-key").fill("not a key");
  if (SHOTS) await page.screenshot({ animations: "disabled", path: `${SHOTS}/git-form.png` });

  // The server's reason shows in the form, which keeps what was typed.
  await page.getByTestId("git-access-save").click();
  await expect(page.getByTestId("git-access-error")).toContainText(".pem file");
  await page.getByTestId("git-kind-token").click();
  await page.getByTestId("git-token").fill("secret-token");
  await page.getByTestId("git-access-save").click();
  const row = page.getByTestId("git-access-row");
  await expect(row).toContainText("github.com/acme/*");
  await expect(row).toContainText("yaaf/*");

  // Nothing of the credential comes back, and it stays when it is left empty.
  const saved = (await (await request.get("/v1/git-access")).json()).gitAccess[0];
  expect(JSON.stringify(saved)).not.toContain("secret-token");
  await row.getByRole("button", { name: "github.com/acme/*" }).click();
  await expect(page.getByTestId("git-token")).toHaveValue("");
  await page.getByTestId("git-push").fill("yaaf/*\nbots/*");
  await page.getByRole("switch", { name: "Let agents open pull requests" }).click();
  await page.getByTestId("git-access-save").click();
  await expect(row).toContainText("yaaf/*, bots/*");
  await expect(row).toContainText("and open pull requests");

  await page.getByTestId("git-access-test").click();
  await page.getByTestId("git-test-repository").fill("github.com/other/repo");
  await page.getByTestId("git-access-run-test").click();
  await expect(page.getByTestId("git-test-result")).toContainText("isn't for https://github.com/other/repo");
  await page.getByRole("button", { name: "Close" }).last().click();
  if (SHOTS) await page.screenshot({ animations: "disabled", path: `${SHOTS}/git-list.png` });

  const { id: agentId } = await createAgent(request, uniqueName("coder"));
  await page.goto(`/agents/${agentId}/build`);
  await page.getByTestId("add-repository").click();
  const repo = page.getByTestId("repository-row");
  await repo.getByLabel("Repository address").fill("https://github.com/acme/shop");
  await repo.getByLabel("Branch").fill("next");
  if (SHOTS) await page.getByTestId("repositories").screenshot({ animations: "disabled", path: `${SHOTS}/git-agent.png` });
  await page.getByTestId("save-version-btn").click();
  await page.getByTestId("publish-confirm").click();
  const latest = async () => {
    const agent = await (await request.get(`/v1/agents/${agentId}`)).json();
    return agent.versions[String(agent.latestVersion)].runtime.repositories;
  };
  await expect.poll(latest).toEqual([{ url: "https://github.com/acme/shop", branch: "next" }]);

  // An empty list of branches means none.
  const { id: quietId } = await createAgent(request, uniqueName("reader"), { harness: "claude-agent-sdk", model: "claude-haiku-4-5", repositories: [{ url: "https://github.com/acme/shop", push: [] }] });
  await page.goto(`/agents/${quietId}/build`);
  await expect(page.getByLabel("Pushes")).toHaveValue("read");
  await page.getByLabel("Pushes").selectOption("push");
  await expect(page.getByLabel("Pushes")).toHaveValue("push");

  // This server runs agents as processes, which can't have repositories.
  const run = await (await request.post(`/v1/agents/${agentId}/runs`, { data: { prompt: "hello" } })).json();
  await expect.poll(async () => (await (await request.get(`/v1/runs/${run.id}`)).json()).error ?? "").toContain("need the docker, kubernetes or gke-gvisor driver");

  await deleteAgent(request, agentId);
  await page.goto("/integrations?tab=git");
  await page.getByTestId("git-access-delete").click();
  await page.getByTestId("git-access-delete-confirm").click();
  await expect(page.getByText("No Git access")).toBeVisible();
});
