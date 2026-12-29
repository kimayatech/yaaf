import type { AccountStatus } from "@yaaf-ai/react";
import { client } from "../api/client";

/** Pages of the account page that a link may ask for, such as /account?next=settings. */
export const NEXT_PATTERN = /^[a-z0-9-]{1,40}$/;

/** Leaves Studio for the operator's account page. */
export async function openAccountPage(orgId: string, next?: string): Promise<void> {
  const { url, token } = await client.createAccountToken(orgId);
  // A form, so the token stays out of URLs and the logs that keep them.
  const form = document.createElement("form");
  form.method = "post";
  form.action = url;
  for (const [name, value] of Object.entries({ token, ...(next ? { next } : {}) })) {
    const field = document.createElement("input");
    field.type = "hidden";
    field.name = name;
    field.value = value;
    form.append(field);
  }
  document.body.append(form);
  form.submit();
}

/** "Active · 12 days left", or just the status once its last day has passed. */
export function accountStatusText({ status, until }: AccountStatus, now = Date.now()): string {
  const left = until ? Date.parse(until) - now : 0;
  if (!(left > 0)) return status;
  const days = Math.ceil(left / 86_400_000);
  return `${status} · ${days} ${days === 1 ? "day" : "days"} left`;
}
