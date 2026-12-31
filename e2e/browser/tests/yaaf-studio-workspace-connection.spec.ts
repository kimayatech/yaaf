import { expect, test } from "@playwright/test";
import { deleteAgent, testSpec, uniqueName, waitForShell } from "./studio-helpers";

// An admin connects one account for the whole workspace. A tool server set to use it is
// then called with that account, and the end user is never asked to sign in.
test("an admin connects a workspace account, and a tool server uses it for any end user", async ({ page, request }) => {
  const servers = ((await (await request.get("/v1/mcp-servers")).json()) as { servers: { name: string; url: string }[] }).servers;
  const simUrl = servers.find((s) => s.name === "github")!.url;
  const serverName = uniqueName("gh-shared");
  const madeServer = await request.post("/v1/mcp-servers", {
    data: { name: serverName, url: simUrl, auth: { type: "workspace-oauth", provider: "github" } },
  });
  expect(madeServer.status()).toBe(201);
  const server = (await madeServer.json()) as { id: string };
  const madeAgent = await request.post("/v1/agents", {
    data: testSpec(uniqueName("shared-account"), {
      tools: {
        builtIn: { memory: false, workspace: { enabled: false } },
        mcpServers: [{ id: server.id, name: serverName, url: simUrl, auth: { type: "workspace-oauth", provider: "github" } }],
      },
    }),
  });
  expect(madeAgent.ok()).toBeTruthy();
  const agent = (await madeAgent.json()) as { id: string };
  expect((await request.post(`/v1/mcp-servers/${server.id}/grant`, { data: { agentId: agent.id } })).ok()).toBeTruthy();

  const listRepos = async (endUserId: string) => {
    const started = await request.post(`/v1/agents/${agent.id}/runs`, {
      data: { prompt: `call tool: ${serverName}__list_repos {}`, endUserId },
    });
    expect(started.status()).toBe(202);
    const { id } = (await started.json()) as { id: string };
    let run = { status: "running", finalText: "" };
    await expect
      .poll(async () => {
        run = (await (await request.get(`/v1/runs/${id}`)).json()) as typeof run;
        return run.status;
      })
      .not.toBe("running");
    const events = JSON.stringify(await (await request.get(`/v1/runs/${id}/events`)).json());
    expect(events).not.toContain("interrupt.auth_required");
    return events;
  };

  try {
    await page.goto("/integrations?api=http://127.0.0.1:18080");
    await waitForShell(page);
    // The catalog says how the server signs in.
    await page.getByTestId("integrations-tab-mcp").click();
    await expect(page.getByText(`Workspace account · github`).first()).toBeVisible();

    await page.getByTestId("integrations-tab-oauth").click();
    const row = page.getByTestId("workspace-account-github");
    await expect(row).toContainText("No workspace account connected");
    // Until someone connects it, a call says what is missing.
    expect(await listRepos("ada")).toContain("account is not connected");

    const popupPromise = page.waitForEvent("popup");
    await page.getByTestId("workspace-account-connect-github").click();
    const popup = await popupPromise;
    await expect(popup.locator("h1")).toContainText("Connect a github account for the workspace?");
    await popup.getByRole("button", { name: "Continue to github" }).click();
    await expect(popup.locator("h1")).toContainText("Authorize GitHub");
    await popup.locator("#oauth-grant-btn").click();
    await expect(row).toContainText("Workspace account connected");

    // Two end users, neither of whom connected anything, get the workspace's repositories.
    expect(await listRepos("ada")).toContain("yaaf-dev/yaaf");
    expect(await listRepos("grace")).toContain("yaaf-dev/yaaf");

    await page.getByTestId("workspace-account-disconnect-github").click();
    await expect(row).toContainText("No workspace account connected");
    expect(await listRepos("ada")).toContain("account is not connected");
  } finally {
    await request.delete("/v1/connections/github");
    await deleteAgent(request, agent.id);
    await request.delete(`/v1/mcp-servers/${server.id}`);
  }
});
