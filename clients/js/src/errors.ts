/** What went wrong, in a form an app can act on. */
export interface YaafErrorInfo {
  /**
   * From yaaf: `token_invalid`, `run_limit`, `budget_reached`, `busy`, `not_deployed`,
   * `agent_archived`, `not_found`, `action_answered` and others that may be added.
   * From this SDK: `network` (yaaf can't be reached), `session` (getSession failed),
   * `closed` (the chat was destroyed) and `unknown`.
   */
  code: string;
  message: string;
  /** Whose limit or budget it is, for `run_limit` and `budget_reached`: `user`, `account` or `workspace`. */
  scope?: string;
  /** HTTP status, when yaaf answered. */
  status?: number;
  /** Seconds to wait before trying again. */
  retryAfter?: number;
}

export class YaafError extends Error implements YaafErrorInfo {
  readonly code: string;
  readonly scope?: string;
  readonly status?: number;
  readonly retryAfter?: number;

  constructor(info: YaafErrorInfo) {
    super(info.message);
    this.name = "YaafError";
    this.code = info.code;
    this.scope = info.scope;
    this.status = info.status;
    this.retryAfter = info.retryAfter;
  }

  toJSON(): YaafErrorInfo {
    return {
      code: this.code,
      message: this.message,
      ...(this.scope !== undefined ? { scope: this.scope } : {}),
      ...(this.status !== undefined ? { status: this.status } : {}),
      ...(this.retryAfter !== undefined ? { retryAfter: this.retryAfter } : {}),
    };
  }
}

export async function errorFrom(res: Response): Promise<YaafError> {
  const text = await res.text().catch(() => "");
  let body: { error?: unknown; code?: unknown; scope?: unknown } | undefined;
  try {
    body = JSON.parse(text) as typeof body;
  } catch {
    body = undefined; // a proxy's HTML page, for example
  }
  const wait = Number(res.headers.get("Retry-After") ?? NaN);
  return new YaafError({
    code: typeof body?.code === "string" ? body.code : res.status === 401 ? "token_invalid" : "unknown",
    message: typeof body?.error === "string" ? body.error : `yaaf answered HTTP ${res.status}`,
    ...(typeof body?.scope === "string" ? { scope: body.scope } : {}),
    status: res.status,
    ...(wait >= 0 ? { retryAfter: wait } : {}),
  });
}

export function toYaafError(err: unknown): YaafError {
  if (err instanceof YaafError) return err;
  return new YaafError({ code: "unknown", message: err instanceof Error ? err.message : String(err) });
}
