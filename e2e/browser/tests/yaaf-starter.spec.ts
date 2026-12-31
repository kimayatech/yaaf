import { expect, test } from "@playwright/test";
import { execFile } from "node:child_process";
import * as fs from "node:fs";
import * as path from "node:path";
import { promisify } from "node:util";
import { copyStarter, startStarter } from "./starter";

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
    // Someone without the secret gets the same answer whatever they send.
    const junk = await fetch(`${url}/mcp`, { method: "POST", body: "{not json" });
    expect(junk.status).toBe(401);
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

test("the starter's setup leaves alone what it didn't make, and picks up after a run that stopped halfway", async ({ request, baseURL }) => {
  const dir = copyStarter();
  const env = { ...process.env, YAAF_URL: baseURL!, YAAF_HARNESS: "claude-agent-sdk" };
  const setup = () => promisify(execFile)(process.execPath, ["setup.mjs"], { cwd: dir, env });
  const theirs = { name: "orders", url: "https://orders.example.com/mcp", transport: "streamable-http", auth: { type: "none" }, accessMode: "opt-in", enabled: true };
  const made = (await (await request.post("/v1/mcp-servers", { data: theirs })).json()) as { id: string };
  let agentId = "";
  try {
    // Someone else's server with the same name: setup stops before it changes anything.
    const refused = await setup().catch((err: { stderr: string }) => err);
    expect((refused as { stderr: string }).stderr).toContain("already has a tool server named `orders`");
    const kept = (await (await request.get("/v1/mcp-servers")).json()) as { servers: { id: string; url: string }[] };
    expect(kept.servers.find((s) => s.id === made.id)?.url).toBe(theirs.url);
    const secrets = (await (await request.get("/v1/secrets")).json()) as { secrets: { name: string }[] };
    expect(secrets.secrets.map((s) => s.name)).not.toContain("orders-tools");
    expect(fs.existsSync(path.join(dir, ".env"))).toBe(false);
    await request.delete(`/v1/mcp-servers/${made.id}`);

    // A .env from another yaaf doesn't make this workspace's secret setup's own.
    await request.post("/v1/secrets", { data: { name: "orders-tools", value: "theirs" } });
    fs.writeFileSync(path.join(dir, ".env"), "SETUP_YAAF_URL=http://another.example\nORDERS_TOOLS_SECRET=from-elsewhere\n");
    const kept2 = await setup().catch((err: { stderr: string }) => err);
    expect((kept2 as { stderr: string }).stderr).toContain("already has a secret named `orders-tools`");
    await request.delete("/v1/secrets/orders-tools");

    // An agent id left from another yaaf: setup makes a new agent. Settings in .env are read.
    fs.writeFileSync(path.join(dir, ".env"), `YAAF_AGENT_ID=agt_from_elsewhere\nYAAF_URL=${baseURL}\n`);
    delete (env as Record<string, string | undefined>).YAAF_URL;
    const { stdout } = await setup();
    expect(stdout).toContain("Start the app with `npm start`");
    agentId = /YAAF_AGENT_ID=(\S+)/.exec(fs.readFileSync(path.join(dir, ".env"), "utf8"))![1];
    expect(agentId).not.toBe("agt_from_elsewhere");
    expect((await request.get(`/v1/agents/${agentId}`)).ok()).toBe(true);

    // A .env written before setup saved where its things are still counts as its own.
    const envPath = path.join(dir, ".env");
    const old = fs.readFileSync(envPath, "utf8").split("\n").filter((l) => !l.startsWith("SETUP_")).join("\n");
    fs.writeFileSync(envPath, old);
    await setup();
    expect(fs.readFileSync(envPath, "utf8")).toContain(`YAAF_AGENT_ID=${agentId}`);

    // A secret saved for another yaaf isn't stored in this one.
    const before = /ORDERS_TOOLS_SECRET=(\S+)/.exec(fs.readFileSync(envPath, "utf8"))![1];
    fs.writeFileSync(envPath, fs.readFileSync(envPath, "utf8").replace(/SETUP_WORKSPACE=.*/, "SETUP_WORKSPACE=another"));
    const other = await setup().catch((err: { stderr: string }) => err);
    expect((other as { stderr: string }).stderr).toContain("that this script didn't make");
    fs.writeFileSync(envPath, fs.readFileSync(envPath, "utf8").replace("SETUP_WORKSPACE=another\n", ""));
    await setup();
    expect(fs.readFileSync(envPath, "utf8")).toContain(`ORDERS_TOOLS_SECRET=${before}`);

    // The tool server was removed in Studio: setup still knows the secret is its own.
    const list = async () => ((await (await request.get("/v1/mcp-servers")).json()) as { servers: { id: string; name: string }[] }).servers.filter((x) => x.name === "orders");
    await request.delete(`/v1/mcp-servers/${(await list())[0].id}`);
    await setup();
    expect(await list()).toHaveLength(1);

    // A run that stops halfway, here on an agent yaaf refuses, doesn't lock the next one out.
    await request.delete(`/v1/agents/${agentId}`);
    await request.delete(`/v1/mcp-servers/${(await list())[0].id}`);
    await request.delete("/v1/secrets/orders-tools");
    fs.rmSync(path.join(dir, ".env"));
    env.YAAF_URL = baseURL!;
    agentId = "";
    const halfway = await promisify(execFile)(process.execPath, ["setup.mjs"], { cwd: dir, env: { ...env, YAAF_HARNESS: "no-such-harness-x", YAAF_MODEL: "" } }).catch((err: { stderr: string }) => err);
    expect((halfway as { stderr: string }).stderr).toContain("/v1/agents");
    expect(await list()).toHaveLength(1);
    await setup();
    agentId = /YAAF_AGENT_ID=(\S+)/.exec(fs.readFileSync(path.join(dir, ".env"), "utf8"))![1];
    expect((await request.get(`/v1/agents/${agentId}`)).ok()).toBe(true);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
    if (agentId) await request.delete(`/v1/agents/${agentId}`);
    const { servers } = (await (await request.get("/v1/mcp-servers")).json()) as { servers: { id: string; name: string }[] };
    for (const s of servers.filter((x) => x.name === "orders")) await request.delete(`/v1/mcp-servers/${s.id}`);
    await request.delete("/v1/secrets/orders-tools");
  }
});
