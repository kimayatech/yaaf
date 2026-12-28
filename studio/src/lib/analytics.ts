import type { Me } from "@yaaf-ai/react";
import type { CaptureResult, PostHog, Properties } from "posthog-js";

// Studio sends no analytics unless whoever runs it sets YAAF_STUDIO_POSTHOG_KEY and
// YAAF_STUDIO_POSTHOG_HOST on the control plane, which then serves them in this file.
// posthog-js is only downloaded in that case.
const CONFIG_URL = "/studio-config.json";

interface StudioConfig {
  posthog?: { key: string; host: string };
}

// Segments that are followed by an ID or a version, such as /agents/agt_123.
const BEFORE_ID = new Set(["agents", "threads", "runs", "evals", "fleet", "mcp", "versions"]);

/** A Studio path without IDs: /agents/agt_123/versions/4 becomes /agents/:id/versions/:id. */
export function cleanPath(path: string): string {
  const parts = path.split("/");
  return parts.map((p, i) => (p && p !== "new" && BEFORE_ID.has(parts[i - 1]) ? ":id" : p)).join("/");
}

function cleanValue(key: string, value: unknown, origin: string): unknown {
  if (Array.isArray(value)) return value.map((v) => cleanValue(key, v, origin));
  if (value && typeof value === "object") return cleanProperties(value as Properties, origin);
  if (typeof value !== "string") return value;
  // Search parameters hold search text, emails and the page to return to.
  if (value.startsWith(`${origin}/`) || value === origin) return origin + cleanPath(value.slice(origin.length).split(/[?#]/)[0]);
  if (key.endsWith("pathname") || key.endsWith("href")) return cleanPath(value.split(/[?#]/)[0]);
  return value;
}

function cleanProperties(props: Properties, origin: string): Properties {
  return Object.fromEntries(Object.entries(props).map(([k, v]) => [k, cleanValue(k, v, origin)]));
}

/** Drops IDs, search parameters and page titles, which can name agents and people. */
export function cleanEvent(event: CaptureResult | null, origin: string): CaptureResult | null {
  if (!event) return null;
  const { title: _title, ...properties } = cleanProperties(event.properties, origin);
  return {
    ...event,
    properties,
    $set: event.$set && cleanProperties(event.$set, origin),
    $set_once: event.$set_once && cleanProperties(event.$set_once, origin),
  };
}

async function load(): Promise<PostHog | null> {
  try {
    const res = await fetch(CONFIG_URL);
    // Without a control plane in front (vite preview), this path answers with index.html.
    if (!res.ok || !res.headers.get("content-type")?.includes("json")) return null;
    const { posthog: config } = (await res.json()) as StudioConfig;
    if (!config) return null;
    const { default: posthog } = await import("posthog-js");
    posthog.init(config.key, {
      api_host: config.host,
      defaults: "2026-08-30",
      // Studio shows prompts, conversations and keys, so only page views and unlabelled clicks are sent.
      mask_all_text: true,
      mask_all_element_attributes: true,
      disable_session_recording: true,
      capture_heatmaps: false,
      capture_exceptions: false,
      capture_dead_clicks: false,
      disable_surveys: true,
      before_send: (event) => cleanEvent(event, window.location.origin),
    });
    return posthog;
  } catch {
    // Analytics must never get in the way of Studio.
    return null;
  }
}

let loaded: Promise<PostHog | null> | undefined;

/** Starts analytics on the first call. Resolves to null when they are off. */
export function startAnalytics(): Promise<PostHog | null> {
  return (loaded ??= load());
}

/** Ties events to the signed-in person by a hash of their email, never the email itself. */
export async function identifyUser(me: Me): Promise<void> {
  const posthog = await startAnalytics();
  // crypto.subtle is missing on plain-HTTP origins.
  if (!posthog || me.authMethod !== "session" || !me.email || !crypto.subtle) return;
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(me.email.trim().toLowerCase()));
  const id = "user_" + Array.from(new Uint8Array(digest).slice(0, 16), (b) => b.toString(16).padStart(2, "0")).join("");
  const previous = posthog.get_distinct_id();
  if (previous === id) return;
  // Someone else was signed in on this browser: don't merge the two people.
  if (previous.startsWith("user_")) posthog.reset();
  posthog.identify(id);
}

/** Forgets the person on sign-out. */
export async function forgetUser(): Promise<void> {
  (await startAnalytics())?.reset();
}
