import { YaafError, errorFrom } from "./errors.js";
import type { YaafSession } from "./transport.js";
import { trimSlashes } from "./url.js";

export interface YaafServerOptions {
  /** Address of yaaf as your server reaches it. */
  baseUrl: string;
  /** Developer API key. Leave it out only for a local yaaf without sign-in. */
  apiKey?: string;
  /** Address of yaaf as browsers reach it, if that is another one. */
  publicUrl?: string;
  /** Replaces the global fetch. */
  fetch?: typeof fetch;
  /** How long to wait for yaaf. Default 10 seconds. */
  timeoutMs?: number;
}

export interface CreateSessionOptions {
  /** Your own id for the signed-in user. Take it from your session, never from the request's body. */
  endUserId: string;
  /**
   * Your own id for the customer this user belongs to, if your customers are companies or
   * teams. Users of different accounts share nothing, even when their endUserId is the same.
   */
  accountId?: string;
  /** The agents this user may talk to. */
  agentIds: string[];
  /** Which deployment of the agents to run. Default "prod". */
  environment?: "prod" | "dev";
}

export interface CreateRunOptions {
  /** What the agent should do. */
  prompt: string;
  /** Continue this thread. Left out, the run starts a new one. */
  threadId?: string;
  /** Your own id for the user the run is for. Their memory and connected accounts apply. */
  endUserId?: string;
  /** Your own id for the customer that user belongs to. */
  accountId?: string;
  /** Which deployment of the agent to run. Left out, the newest version runs. */
  environment?: "prod" | "dev";
  /** Git repositories for the new thread, in place of the agent's. */
  repositories?: { url: string; branch?: string; depth?: number; path?: string; push?: string[]; readOnly?: boolean }[];
}

/** A run as the API returns it. */
export interface YaafRun {
  id: string;
  threadId: string;
  agentId: string;
  status: "running" | "completed" | "failed" | "cancelled";
  finalText?: string;
  error?: string;
  inputTokens: number;
  outputTokens: number;
  costUsd: number;
  durationMs: number;
  createdAt: string;
  updatedAt: string;
  [field: string]: unknown;
}

export interface YaafServer {
  /** Makes a session for one end user, to send to their browser. It lasts an hour. */
  createSession(options: CreateSessionOptions): Promise<YaafSession & { token: string; expiresAt: string }>;
  /** Starts a run nobody is watching and returns at once. Read the result with getRun or a webhook. */
  createRun(agentId: string, options: CreateRunOptions): Promise<YaafRun>;
  /** Reads a run: its status and, once it has finished, its answer, tokens and cost. */
  getRun(runId: string): Promise<YaafRun>;
  /** Stops a run. The run it returns can still say "running" for a moment while it ends. */
  cancelRun(runId: string): Promise<YaafRun>;
}

/** For your server only: it holds the API key. */
export function createYaafServer(options: YaafServerOptions): YaafServer {
  if (typeof document !== "undefined") throw new Error("createYaafServer holds an API key: use it on your server only");
  const base = trimSlashes(options.baseUrl);
  async function call<T>(method: string, path: string, body?: unknown): Promise<T> {
    let res: Response;
    try {
      res = await (options.fetch ?? fetch)(base + path, {
        method,
        headers: {
          ...(body !== undefined ? { "Content-Type": "application/json" } : {}),
          ...(options.apiKey ? { "X-Yaaf-API-Key": options.apiKey } : {}),
        },
        ...(body !== undefined ? { body: JSON.stringify(body) } : {}),
        signal: AbortSignal.timeout(options.timeoutMs ?? 10_000),
      });
    } catch (err) {
      throw new YaafError({ code: "network", message: `yaaf can't be reached: ${err instanceof Error ? err.message : err}` });
    }
    if (!res.ok) throw await errorFrom(res);
    return (await res.json()) as T;
  }
  return {
    async createSession({ endUserId, accountId, agentIds, environment }) {
      if (!endUserId) throw new Error("createSession needs an endUserId");
      if (!agentIds?.length) throw new Error("createSession needs agentIds: a token without them reaches every agent");
      if (accountId === "") throw new Error("createSession got an empty accountId: leave it out for a user without an account");
      const asked = Date.now();
      const { token, expiresIn } = await call<{ token: string; expiresIn: number }>("POST", "/v1/auth/end-user-token", {
        endUserId,
        ...(accountId !== undefined ? { accountId } : {}),
        agentIds,
        ...(environment ? { environment } : {}),
      });
      return {
        baseUrl: options.publicUrl !== undefined ? trimSlashes(options.publicUrl) : base,
        token,
        expiresAt: new Date(asked + expiresIn * 1000).toISOString(),
      };
    },
    async createRun(agentId, run) {
      if (!agentId) throw new Error("createRun needs an agent id");
      if (!run?.prompt?.trim()) throw new Error("createRun needs a prompt");
      return call("POST", `/v1/agents/${encodeURIComponent(agentId)}/runs`, run);
    },
    async getRun(runId) {
      return call("GET", `/v1/runs/${encodeURIComponent(runId)}`);
    },
    async cancelRun(runId) {
      return call("POST", `/v1/runs/${encodeURIComponent(runId)}/cancel`);
    },
  };
}

export { YaafError } from "./errors.js";
export type { YaafErrorInfo } from "./errors.js";
export type { YaafSession } from "./transport.js";
