import { YaafError, errorFrom } from "./errors.js";
import type { YaafSession } from "./transport.js";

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

export interface YaafServer {
  /** Makes a session for one end user, to send to their browser. It lasts an hour. */
  createSession(options: CreateSessionOptions): Promise<YaafSession & { token: string; expiresAt: string }>;
}

/** For your server only: it holds the API key. */
export function createYaafServer(options: YaafServerOptions): YaafServer {
  if (typeof document !== "undefined") throw new Error("createYaafServer holds an API key: use it on your server only");
  const base = options.baseUrl.replace(/\/+$/, "");
  return {
    async createSession({ endUserId, accountId, agentIds, environment }) {
      if (!endUserId) throw new Error("createSession needs an endUserId");
      if (!agentIds?.length) throw new Error("createSession needs agentIds: a token without them reaches every agent");
      if (accountId === "") throw new Error("createSession got an empty accountId: leave it out for a user without an account");
      const asked = Date.now();
      let res: Response;
      try {
        res = await (options.fetch ?? fetch)(`${base}/v1/auth/end-user-token`, {
          method: "POST",
          headers: {
            "Content-Type": "application/json",
            ...(options.apiKey ? { "X-Yaaf-API-Key": options.apiKey } : {}),
          },
          body: JSON.stringify({ endUserId, ...(accountId !== undefined ? { accountId } : {}), agentIds, ...(environment ? { environment } : {}) }),
          signal: AbortSignal.timeout(options.timeoutMs ?? 10_000),
        });
      } catch (err) {
        throw new YaafError({ code: "network", message: `yaaf can't be reached: ${err instanceof Error ? err.message : err}` });
      }
      if (!res.ok) throw await errorFrom(res);
      const { token, expiresIn } = (await res.json()) as { token: string; expiresIn: number };
      return {
        baseUrl: options.publicUrl?.replace(/\/+$/, "") ?? base,
        token,
        expiresAt: new Date(asked + expiresIn * 1000).toISOString(),
      };
    },
  };
}

export { YaafError } from "./errors.js";
export type { YaafErrorInfo } from "./errors.js";
export type { YaafSession } from "./transport.js";
