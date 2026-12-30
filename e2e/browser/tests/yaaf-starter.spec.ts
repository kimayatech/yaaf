import { expect, test } from "@playwright/test";
import { startStarter } from "./starter";

/** Calls the starter's tool server the way yaaf does, or the way someone else might try to. */
async function callTool(url: string, headers: Record<string, string>, name: string, args: Record<string, unknown>) {
  const res = await fetch(`${url}/mcp`, {
    method: "POST",
    headers: { "Content-Type": "application/json", ...headers },
    body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "tools/call", params: { name, arguments: args } }),
  });
  return { status: res.status, text: await res.text() };
}

// The starter is what the tutorial builds: a product with its own API and sign-in, a tool
// server over that API, and the agent in the page. This runs it as its README says, against
// the test server, with a simulated model that calls the tools it is told to.
test("the starter app: the agent reads and changes only the signed-in customer's orders", async ({ page, request, baseURL }) => {
  test.setTimeout(120_000);
  const starter = await startStarter(baseURL!, request, { YAAF_HARNESS: "claude-agent-sdk" });
  const { url, agentId, secret } = starter;
  try {
    const servers = ((await (await request.get("/v1/mcp-servers")).json()) as { servers: { name: string; allowedAgentIds?: string[]; auth: { sendIdentity?: boolean } }[] }).servers.filter(
      (s) => s.name === "orders",
    );
    expect(servers).toHaveLength(1);
    expect(servers[0].allowedAgentIds).toEqual([agentId]);
    expect(servers[0].auth.sendIdentity).toBe(true);
    const agent = (await (await request.get(`/v1/agents/${agentId}`)).json()) as { latestVersion: number };
    expect(agent.latestVersion).toBe(2);

    // The tool server answers yaaf only, and each user gets their own orders only.
    expect((await callTool(url, {}, "list_orders", {})).status).toBe(401);
    expect((await callTool(url, { Authorization: "Bearer wrong", "X-Yaaf-End-User-Id": "ada" }, "list_orders", {})).status).toBe(401);
    const asGrace = { Authorization: `Bearer ${secret}`, "X-Yaaf-End-User-Id": "grace" };
    expect((await callTool(url, asGrace, "get_order", { id: "A-1001" })).text).toContain("There is no order A-1001");
    expect((await callTool(url, { Authorization: `Bearer ${secret}` }, "list_orders", {})).text).toContain("for no user");
    // Another site can't get a session with the customer's cookie.
    const foreign = await fetch(`${url}/api/yaaf-session`, { method: "POST", headers: { Origin: "https://evil.example", Cookie: "user=ada" } });
    expect(foreign.status).toBe(403);

    await page.goto(url);
    const orders = page.locator("#orders tr");
    await expect(orders).toHaveCount(2);
    const send = async (text: string) => {
      await page.getByLabel("Message").fill(text);
      await page.getByRole("button", { name: "Send" }).click();
    };
    const replies = page.locator("#messages .agent");

    // The agent reads Ada's orders through the tool server, which got her id from yaaf.
    await send("call tool: orders__list_orders {}");
    await expect(replies.last()).toContainText("Standing desk");
    await expect(replies.last()).not.toContainText("Mechanical keyboard");

    // It points at an order on the page.
    await send('call tool: app__show_order {"id":"A-1002"}');
    await expect(page.locator('#orders tr[aria-current="true"]')).toContainText("Monitor arm");

    // A refund waits for the customer, then shows in the product's own data.
    await send('call tool: orders__refund_order {"id":"A-1001","reason":"arrived broken"}');
    await expect(page.getByText("The assistant wants to refund order A-1001.")).toBeVisible();
    await expect(orders.first()).toContainText("delivered");
    await page.getByRole("button", { name: "Refund it" }).click();
    await expect(orders.first()).toContainText("refunded");
    await expect(replies.last()).toContainText("refunded");

    // A refusal leaves the order alone.
    await send('call tool: orders__refund_order {"id":"A-1002","reason":"changed my mind"}');
    await page.getByRole("button", { name: "Don't" }).click();
    await expect(page.locator("#status")).toHaveText("");
    await expect(orders.nth(1)).toContainText("shipped");

    // Someone else signs in: their own orders, their own conversation.
    await page.getByLabel("Signed in as").selectOption("grace");
    await expect(orders).toHaveCount(1);
    await expect(page.locator("#messages p")).toHaveCount(0);
    await send("call tool: orders__list_orders {}");
    await expect(replies.last()).toContainText("Mechanical keyboard");
    await expect(replies.last()).not.toContainText("Standing desk");
    await send('call tool: orders__get_order {"id":"A-1001"}');
    await expect(replies.last()).toContainText("There is no order A-1001");
  } finally {
    await starter.stop();
  }
});
