import { YaafClient } from "@yaaf-ai/react";

const STORAGE_KEY = "yaaf.apiBase";

/**
 * API base URL: ?api= (remembered for the browser session), then VITE_YAAF_API_URL,
 * then the page's own origin (Studio served by the control plane, or the Vite dev proxy).
 */
function resolveApiBase(): string {
  if (typeof window === "undefined") return "http://127.0.0.1:8080";
  const fromQuery = new URLSearchParams(window.location.search).get("api");
  if (fromQuery) {
    try {
      sessionStorage.setItem(STORAGE_KEY, fromQuery);
    } catch {
      // ignore
    }
    return fromQuery;
  }
  try {
    const saved = sessionStorage.getItem(STORAGE_KEY);
    if (saved) return saved;
  } catch {
    // ignore
  }
  const env = import.meta.env.VITE_YAAF_API_URL as string | undefined;
  if (env) return env;
  // In dev, Vite proxies /v1 to the control plane (vite.config.ts), so the page's own
  // origin works and session cookies stay same-origin.
  return window.location.origin;
}

export const API_BASE = resolveApiBase();
export const client = new YaafClient(API_BASE);

/** End-user id Studio uses for playground threads and OAuth connections. */
export const STUDIO_END_USER = "studio-user";

const WORKSPACE_KEY = "yaaf.workspace";

function savedWorkspace(): string | undefined {
  try {
    return localStorage.getItem(WORKSPACE_KEY) || undefined;
  } catch {
    return undefined;
  }
}

client.setWorkspace(savedWorkspace());

/**
 * Switch the workspace Studio acts in (sent as X-Yaaf-Workspace) and remember it.
 * Callers should reset cached queries afterwards, since every list changes.
 */
export function selectWorkspace(id: string | undefined): void {
  client.setWorkspace(id);
  try {
    if (id) localStorage.setItem(WORKSPACE_KEY, id);
    else localStorage.removeItem(WORKSPACE_KEY);
  } catch {
    // ignore
  }
}
