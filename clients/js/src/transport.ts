import { YaafError, errorFrom } from "./errors.js";

/** What your server gives the browser: see createYaafServer in "@yaaf-ai/client/server". */
export interface YaafSession {
  /** Address of yaaf as the browser reaches it. */
  baseUrl: string;
  /** End-user token. Leave it out only for a local yaaf without sign-in. */
  token?: string;
  /** When the token ends: a Date, an ISO string or milliseconds. Read from the token if absent. */
  expiresAt?: string | number | Date;
}

export type GetSession = () => YaafSession | Promise<YaafSession>;

interface Current extends YaafSession {
  endsAt: number;
}

/** Renew this long before a token ends, so no request leaves with one about to end. */
const RENEW_EARLY_MS = 60_000;
/** Use a new token at least this long, whatever a wrong clock on this device says. */
const MIN_USE_MS = 5 * 60_000;

/** Requests to yaaf with a session that renews itself. */
export class Transport {
  private current?: Current;
  private pending?: Promise<Current>;
  private getSession: GetSession;

  constructor(
    source: GetSession | YaafSession,
    private readonly doFetch: typeof fetch,
  ) {
    this.renewable = typeof source === "function";
    this.getSession = typeof source === "function" ? source : () => source;
    if (typeof source !== "function") this.current = check(source);
  }

  private renewable: boolean;

  /** Replaces the session. A renewal already under way no longer counts. */
  setSession(s: YaafSession): void {
    this.current = check(s);
    this.pending = undefined;
    if (!this.renewable) this.getSession = () => s;
  }

  private session(rejected?: string): Promise<Current> {
    const cur = this.current;
    if (cur && cur.token !== rejected && (!this.renewable || cur.endsAt - Date.now() > RENEW_EARLY_MS)) {
      return Promise.resolve(cur);
    }
    // One renewal at a time, shared by every request that needs it.
    if (!this.pending) {
      const mine: Promise<Current> = (async () => this.getSession())().then(
        (s) => {
          const next = check(s);
          if (this.pending !== mine) return this.current ?? next;
          this.current = next;
          this.pending = undefined;
          return next;
        },
        (err: unknown) => {
          if (this.pending === mine) this.pending = undefined;
          throw new YaafError({
            code: "session",
            message: `getSession failed: ${err instanceof Error ? err.message : String(err)}`,
          });
        },
      );
      this.pending = mine;
    }
    return this.pending;
  }

  /** Sends a request, once more with a new token if yaaf refuses the first. Throws YaafError. */
  async request(path: string, init: RequestInit = {}): Promise<Response> {
    let s = await this.session();
    let res = await this.send(s, path, init);
    if (res.status === 401 && this.renewable) {
      const refused = s.token;
      s = await this.session(refused);
      if (s.token !== refused) {
        void res.body?.cancel().catch(() => {});
        res = await this.send(s, path, init);
      }
    }
    if (!res.ok) throw await errorFrom(res);
    return res;
  }

  async json<T>(path: string, method = "GET", body?: unknown): Promise<T> {
    const res = await this.request(path, {
      method,
      headers: body === undefined ? {} : { "Content-Type": "application/json" },
      ...(body === undefined ? {} : { body: JSON.stringify(body) }),
    });
    try {
      return (await res.json()) as T;
    } catch {
      throw new YaafError({ code: "network", message: "The answer from yaaf was cut off", status: res.status });
    }
  }

  private async send(s: Current, path: string, init: RequestInit): Promise<Response> {
    try {
      return await this.doFetch(s.baseUrl.replace(/\/+$/, "") + path, {
        ...init,
        cache: "no-store",
        headers: {
          ...(init.headers as Record<string, string> | undefined),
          ...(s.token ? { Authorization: `Bearer ${s.token}` } : {}),
        },
      });
    } catch (err) {
      if ((init.signal as AbortSignal | undefined)?.aborted) throw err;
      throw new YaafError({ code: "network", message: "yaaf can't be reached" });
    }
  }
}

function check(s: YaafSession): Current {
  if (!s || typeof s.baseUrl !== "string") throw new Error("the session needs a baseUrl");
  if (s.token !== undefined && s.token.split(".").length !== 3) {
    // An API key in a browser gives every visitor the whole workspace.
    throw new Error("the session's token must be an end-user token. Keep API keys on your server");
  }
  return { ...s, endsAt: Math.max(endOf(s), Date.now() + RENEW_EARLY_MS + MIN_USE_MS) };
}

function endOf(s: YaafSession): number {
  if (s.expiresAt !== undefined) {
    const t = new Date(s.expiresAt).getTime();
    if (!Number.isNaN(t)) return t;
  }
  try {
    const part = (s.token ?? "").split(".")[1].replace(/-/g, "+").replace(/_/g, "/");
    const exp = (JSON.parse(atob(part)) as { exp?: unknown }).exp;
    if (typeof exp === "number") return exp * 1000;
  } catch {
    // Not readable: yaaf's 401 says when it has ended.
  }
  return Infinity;
}
