import { YaafApiError } from "@yaaf-ai/react";

/** HTTP status of an API error, 0 for network failures, undefined for anything else. */
export function errorStatus(err: unknown): number | undefined {
  if (err instanceof YaafApiError) return err.status;
  // fetch() rejects with a TypeError when the server can't be reached (DNS, CORS, offline).
  if (err instanceof TypeError) return 0;
  return undefined;
}

export const isUnauthorized = (err: unknown) => errorStatus(err) === 401;
export const isForbidden = (err: unknown) => errorStatus(err) === 403;
export const isNotFound = (err: unknown) => errorStatus(err) === 404;

/** The whole organization reached a limit that the operator set, not a workspace's own budget. */
export const isOrganizationLimit = (err: unknown) =>
  err instanceof YaafApiError && (err.body as { code?: string } | undefined)?.code === "organization_limit";

const sentence = (s: string) => s.charAt(0).toUpperCase() + s.slice(1) + (/[.!?]$/.test(s) ? "" : ".");

export interface FriendlyError {
  title: string;
  message: string;
  /** Raw technical detail for the collapsible "Details" section. Never shown by default. */
  details: string;
}

/**
 * Maps an error to text that is safe and useful to show users. Raw server messages
 * (stack traces, SQL, Go error chains) only ever appear in `details`.
 */
export function friendlyError(err: unknown, what = "this"): FriendlyError {
  const status = errorStatus(err);
  const raw = err instanceof Error ? err.message : typeof err === "string" ? err : JSON.stringify(err);
  const details = status !== undefined && status > 0 ? `HTTP ${status}: ${raw}` : raw;
  switch (true) {
    case isOrganizationLimit(err):
      return { title: "Your organization reached a limit", message: sentence(raw ?? ""), details };
    case status === 0:
      return { title: "Can't reach the control plane", message: "Check your network connection, then try again.", details };
    case status === 401:
      return { title: "Your session has expired", message: "Sign in again to continue.", details };
    case status === 403:
      return { title: "You don't have access", message: `Your role doesn't allow you to view or change ${what}. Ask a workspace admin for access.`, details };
    case status === 404:
      return { title: "Not found", message: `We couldn't find ${what}. It may have been deleted.`, details };
    case status === 409:
      return { title: "Conflicting change", message: "Someone else changed this at the same time. Reload and try again.", details };
    case status === 402:
      return {
        title: "Monthly budget reached",
        message: "New runs are paused until next month or until an admin raises the workspace's monthly budget (Settings → Limits & budget).",
        details,
      };
    case status === 400 || status === 422:
      return { title: "The request was rejected", message: "Some values aren't valid. Check the fields and try again.", details };
    case status === 413 || status === 415:
      return { title: "The file was rejected", message: "yaaf can't use this file.", details };
    case status === 429:
      return { title: "Too many requests", message: "A limit was reached. Wait a moment and try again.", details };
    case status !== undefined && status >= 500:
      return { title: "The server had a problem", message: "This is usually temporary. Try again in a moment.", details };
    default:
      return { title: "Something went wrong", message: "An unexpected error occurred. Try again.", details };
  }
}

/** Statuses whose server message explains what to do (validation, limits, budget). */
const REASON_STATUSES = new Set([400, 402, 409, 413, 415, 422, 429]);

/** A Go regexp compile error for an eval case, e.g. "cases[0].expect.regex: error parsing regexp: missing closing ): `(a`". */
const REGEX_VALIDATION = /^cases\[\d+\]\.expect\.regex: error parsing regexp: [^\n{}]+$/;

/**
 * The server's own message, when it is safe and useful to show: a short single
 * line (not a stack trace or a Go error chain), or a regex validation error.
 * Empty otherwise.
 */
export function serverReason(err: unknown): string {
  const status = errorStatus(err);
  if (status === undefined || !REASON_STATUSES.has(status)) return "";
  const raw = (err instanceof Error ? err.message : "").trim();
  if (!raw) return "";
  if (REGEX_VALIDATION.test(raw) && raw.length <= 300) return raw;
  if (raw.length <= 200 && !/[\n{}]|: .*: /.test(raw)) return raw;
  return "";
}

/** One-line friendly description, for toasts. */
export function friendlyMessage(err: unknown, what?: string): string {
  const f = friendlyError(err, what);
  if (isOrganizationLimit(err)) return f.message;
  // For validation problems, limits and the budget, the server's reason is
  // usually what the user needs ("name is required", "retry in 12s", "monthly
  // budget of $50.00 reached").
  const reason = serverReason(err);
  return reason ? `${f.message} Reason: ${reason}` : f.message;
}
