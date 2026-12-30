import { expect, test } from "@playwright/test";
import { createAgent, deleteAgent, uniqueName } from "./studio-helpers";

// The simulated model writes the first half of its answer to this prompt and then holds
// the rest back for a minute, so there is a run to stop.
const SLOW = "Take your time with this one";

test("Stop in the Test tab ends the run, keeps what was written and lets the chat go on", async ({ page, request }) => {
  const agent = await createAgent(request, uniqueName("e2e-stop"));
  try {
    await page.goto(`/agents/${agent.id}/test`);
    const stop = page.getByTestId("chat-stop-btn");
    await expect(stop).toHaveCount(0);
    await page.getByTestId("chat-input").fill(SLOW);
    await page.getByTestId("chat-send-btn").click();

    const answer = page.getByTestId("assistant-message").last();
    await expect(answer).toContainText("Acknowledged");
    await expect(answer).toHaveAttribute("data-state", "running");
    await expect(stop).toBeVisible();
    const began = Date.now();
    await stop.click();

    await expect(answer).toHaveAttribute("data-state", "cancelled");
    expect(Date.now() - began, "the run stops at once, not when the model answers").toBeLessThan(10_000);
    await expect(answer).toContainText("Stopped");
    await expect(answer).toContainText("Acknowledged");
    await expect(answer).not.toContainText("this one");
    await expect(page.getByTestId("yaaf-turn-error")).toHaveCount(0);
    await expect(stop).toHaveCount(0);

    // The run is recorded as stopped, with what the agent had written.
    const runs = (await (await request.get(`/v1/runs?agentId=${agent.id}`)).json()) as {
      runs: Array<{ id: string; status: string; finalText?: string; error?: string }>;
    };
    expect(runs.runs).toHaveLength(1);
    expect(runs.runs[0].status).toBe("cancelled");
    expect(runs.runs[0].finalText).toContain("Acknowledged");
    expect(runs.runs[0].error ?? "").toBe("");

    // The same chat takes the next message.
    await page.getByTestId("chat-input").fill("And now a short answer");
    await page.getByTestId("chat-send-btn").click();
    await expect(page.getByTestId("assistant-message").last()).toContainText("Acknowledged: And now a short answer");
    await expect(page.getByTestId("assistant-message").last()).toHaveAttribute("data-state", "completed");

    // Runs lists it as stopped, and the filter finds it.
    await page.goto(`/runs/${runs.runs[0].id}`);
    await expect(page.getByText("stopped", { exact: true }).first()).toBeVisible();
    await expect(page.getByTestId("run-stop")).toHaveCount(0);
    await expect(page.getByRole("alert")).toHaveCount(0);
    const filtered = (await (await request.get(`/v1/runs?agentId=${agent.id}&status=cancelled`)).json()) as { runs: unknown[] };
    expect(filtered.runs).toHaveLength(1);
  } finally {
    await deleteAgent(request, agent.id);
  }
});

test("Stop run on a run's page ends a run that someone else started", async ({ page, request }) => {
  const agent = await createAgent(request, uniqueName("e2e-stop-page"));
  try {
    const thread = (await (await request.post("/v1/threads", { data: { agentId: agent.id, endUserId: "alice" } })).json()) as { id: string };
    const sent = await request.post(`/v1/threads/${thread.id}/messages`, { data: { content: SLOW } });
    expect(sent.status()).toBe(202);
    const { runId } = (await sent.json()) as { runId: string };

    await page.goto(`/runs/${runId}`);
    await expect(page.getByText("running", { exact: true }).first()).toBeVisible();
    await page.getByTestId("run-stop").click();
    await expect(page.getByText("stopped", { exact: true }).first()).toBeVisible();
    await expect(page.getByTestId("run-stop")).toHaveCount(0);
    await expect(page.getByTestId("run-stop-error")).toHaveCount(0);

    const run = (await (await request.get(`/v1/runs/${runId}`)).json()) as { status: string };
    expect(run.status).toBe("cancelled");
    const events = (await (await request.get(`/v1/runs/${runId}/events`)).json()) as { events: Array<{ type: string }> };
    const ends = events.events.filter((e) => ["run.completed", "run.failed", "run.cancelled"].includes(e.type)).map((e) => e.type);
    expect(ends).toEqual(["run.cancelled"]);
  } finally {
    await deleteAgent(request, agent.id);
  }
});

test("a viewer sees no Stop run button", async ({ page, request }) => {
  const agent = await createAgent(request, uniqueName("e2e-stop-viewer"));
  let runId: string | undefined;
  try {
    const thread = (await (await request.post("/v1/threads", { data: { agentId: agent.id, endUserId: "alice" } })).json()) as { id: string };
    runId = ((await (await request.post(`/v1/threads/${thread.id}/messages`, { data: { content: SLOW } })).json()) as { runId: string }).runId;
    await page.route(
      (u) => u.pathname === "/v1/me",
      async (route) => {
        const me = (await (await route.fetch()).json()) as { principal: { role: string } };
        me.principal.role = "viewer";
        await route.fulfill({ status: 200, json: me });
      },
    );
    await page.goto(`/runs/${runId}`);
    await expect(page.getByText("running", { exact: true }).first()).toBeVisible();
    await expect(page.getByRole("link", { name: "Open thread" })).toBeVisible();
    await expect(page.getByTestId("run-stop")).toHaveCount(0);
  } finally {
    if (runId) await request.post(`/v1/runs/${runId}/cancel`);
    await deleteAgent(request, agent.id);
  }
});
