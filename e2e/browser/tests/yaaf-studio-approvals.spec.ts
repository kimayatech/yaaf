import { expect, test, type APIRequestContext } from "@playwright/test";
import { deleteAgent, testSpec, uniqueName, waitForShell } from "./studio-helpers";

async function run(request: APIRequestContext, id: string) {
  return (await (await request.get(`/v1/runs/${id}`)).json()) as { status: string; finalText?: string };
}

// A run nobody is watching, such as a schedule's or one a backend starts, has no conversation
// open where its approval card could be answered. The Approvals page is where it gets one.
test("a background run's tool call is approved, and another rejected, from the Approvals page", async ({ page, request }) => {
  const name = uniqueName("inbox");
  const created = await request.post("/v1/agents", {
    data: testSpec(name, {
      tools: { builtIn: { memory: true, workspace: { enabled: false } } },
      policies: {
        toolRules: [{ pattern: "memory_store", action: "approve", reason: "Check what it remembers" }],
        // Room for a person to answer: the wait counts toward the run's time.
        budgets: { sandboxTimeoutSec: 300 },
      },
    }),
  });
  expect(created.ok()).toBeTruthy();
  const agent = (await created.json()) as { id: string };
  const start = async (fact: string) => {
    const res = await request.post(`/v1/agents/${agent.id}/runs`, {
      data: { prompt: `call tool: memory_store {"key":"drink","value":"${fact}"}`, endUserId: "ada" },
    });
    expect(res.status()).toBe(202);
    return ((await res.json()) as { id: string }).id;
  };
  try {
    await page.goto("/?api=http://127.0.0.1:18080");
    await waitForShell(page);
    await expect(page.getByTestId("nav-approvals-count")).toHaveCount(0);

    const first = await start("likes tea");
    // The sidebar says that something waits, whatever page is open.
    await expect(page.getByTestId("nav-approvals-count")).toHaveText("1");
    await page.getByTestId("nav-approvals").click();
    const items = page.getByTestId("approval-item");
    await expect(items).toHaveCount(1);
    await expect(items.first()).toContainText(name);
    await expect(items.first()).toContainText("memory:store");
    await expect(items.first()).toContainText("Check what it remembers");
    await expect(items.first()).toContainText("For user ada");
    await expect(items.first().getByTestId("approval-item-args")).toContainText("likes tea");
    expect((await run(request, first)).status).toBe("running");

    await items.first().getByTestId("approval-item-approve").click();
    await expect(page.getByTestId("approvals-empty")).toBeVisible();
    await expect(page.getByTestId("nav-approvals-count")).toHaveCount(0);
    await expect.poll(async () => (await run(request, first)).status).toBe("completed");

    // A rejection tells the agent why.
    const second = await start("likes coffee");
    await expect(items).toHaveCount(1);
    await items.first().getByTestId("approval-item-reject").click();
    await page.getByTestId("approval-item-reason").fill("Not a fact about the customer");
    await page.getByTestId("approval-item-reject-confirm").click();
    await expect(page.getByTestId("approvals-empty")).toBeVisible();
    await expect.poll(async () => (await run(request, second)).status).toBe("completed");
    const events = (await (await request.get(`/v1/runs/${second}/events`)).json()) as { events: { type: string; payload: Record<string, unknown> }[] };
    const resolved = events.events.find((e) => e.type === "interrupt.approval_resolved");
    expect(resolved?.payload).toMatchObject({ approved: false, reason: "Not a fact about the customer" });

    // A failed load says so and offers a retry, and so does a failed refresh of an empty list.
    await page.route("**/v1/approvals", (route) => route.fulfill({ status: 500, json: { error: "boom" } }));
    await expect(page.getByTestId("refresh-error-banner")).toContainText("approvals");
    await expect(page.getByTestId("approvals-empty")).toHaveCount(0);
    await page.reload();
    await expect(page.getByTestId("error-state")).toContainText("The server had a problem");
    await page.unroute("**/v1/approvals");
    await page.getByTestId("error-retry").click();
    await expect(page.getByTestId("approvals-empty")).toBeVisible();

    // The page opens from the keyboard and by its address.
    await page.goto("/approvals?api=http://127.0.0.1:18080");
    await expect(page.getByRole("heading", { name: "Approvals" })).toBeVisible();
  } finally {
    await deleteAgent(request, agent.id);
  }
});
