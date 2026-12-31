import { expect, type APIRequestContext, type Page } from "@playwright/test";

/** A minimal valid agent spec. No MCP servers, so nothing needs OAuth. */
export function testSpec(name: string, overrides: Record<string, unknown> = {}) {
  return {
    metadata: { name, description: "Created by a Studio browser test" },
    instructions: { system: "You are a test agent." },
    runtime: { harness: "claude-agent-sdk", model: "claude-sonnet-4-6" },
    tools: { builtIn: { memory: false, workspace: { enabled: false } } },
    policies: { approvals: {} },
    channels: { web: true },
    ...overrides,
  };
}

export interface AgentRecordLite {
  id: string;
  latestVersion: number;
  environments?: Record<string, number>;
  versions: Record<string, Record<string, any>>;
}

/** Creates an agent through the API (local auth is admin) and returns its record. */
export async function createAgent(
  request: APIRequestContext,
  name: string,
  runtime?: { harness: string; model?: string; clusterId?: string; repositories?: { url: string; push?: string[] }[] },
): Promise<AgentRecordLite> {
  const res = await request.post("/v1/agents", { data: testSpec(name, runtime ? { runtime } : {}) });
  expect(res.ok(), `create agent: ${res.status()} ${await res.text()}`).toBeTruthy();
  return (await res.json()) as AgentRecordLite;
}

export async function getAgent(request: APIRequestContext, id: string): Promise<AgentRecordLite> {
  const res = await request.get(`/v1/agents/${id}`);
  expect(res.ok()).toBeTruthy();
  return (await res.json()) as AgentRecordLite;
}

/** Publishes a new version from outside Studio (as another user would), changing the spec with `edit`. */
export async function publishExternally(
  request: APIRequestContext,
  id: string,
  edit: (spec: Record<string, any>) => void,
  note = "Published by another user",
): Promise<AgentRecordLite> {
  const rec = await getAgent(request, id);
  const spec = structuredClone(rec.versions[String(rec.latestVersion)]);
  delete spec.metadata?.version;
  edit(spec);
  const res = await request.put(`/v1/agents/${id}?note=${encodeURIComponent(note)}`, { data: spec });
  expect(res.ok(), `publish: ${res.status()} ${await res.text()}`).toBeTruthy();
  return (await res.json()) as AgentRecordLite;
}

/** Best-effort cleanup so test agents don't change what later tests see in the Agents list. */
export async function deleteAgent(request: APIRequestContext, id: string | undefined) {
  if (!id) return;
  await request.delete(`/v1/agents/${id}`).catch(() => undefined);
}

export const uniqueName = (prefix: string) => `${prefix}-${Date.now().toString(36)}`;

/** Waits for the Studio shell to be ready. */
export async function waitForShell(page: Page) {
  await expect(page.getByTestId("shell-header")).toBeVisible();
}
