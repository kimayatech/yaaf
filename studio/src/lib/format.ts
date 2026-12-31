const rtf = new Intl.RelativeTimeFormat("en", { numeric: "auto" });
const UNITS: [Intl.RelativeTimeFormatUnit, number][] = [
  ["year", 365 * 24 * 3600],
  ["month", 30 * 24 * 3600],
  ["week", 7 * 24 * 3600],
  ["day", 24 * 3600],
  ["hour", 3600],
  ["minute", 60],
  ["second", 1],
];

/** "3 minutes ago", "yesterday". */
export function relativeTime(iso?: string | Date | null): string {
  if (!iso) return "—";
  const t = typeof iso === "string" ? new Date(iso) : iso;
  if (Number.isNaN(t.getTime()) || t.getFullYear() < 2000) return "—";
  const diff = (t.getTime() - Date.now()) / 1000;
  for (const [unit, secs] of UNITS) {
    if (Math.abs(diff) >= secs || unit === "second") {
      const v = Math.round(diff / secs);
      if (unit === "second" && Math.abs(v) < 10) return "just now";
      return rtf.format(v, unit);
    }
  }
  return "—";
}

const dtf = new Intl.DateTimeFormat("en", { dateStyle: "medium", timeStyle: "short" });
export function dateTime(iso?: string | null): string {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime()) || d.getFullYear() < 2000) return "—";
  return dtf.format(d);
}

const nf = new Intl.NumberFormat("en");
export function num(n?: number | null): string {
  return nf.format(n ?? 0);
}

const compact = new Intl.NumberFormat("en", { notation: "compact", maximumFractionDigits: 1 });
export function compactNum(n?: number | null): string {
  return compact.format(n ?? 0);
}

/** A size such as "12 kB", in steps of 1024 like the limits. */
export function fileSize(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  const kb = bytes / 1024;
  return kb < 1024 ? `${Math.round(kb)} kB` : `${(kb / 1024).toFixed(kb < 10240 ? 1 : 0)} MB`;
}

export function usd(n?: number | null): string {
  const v = n ?? 0;
  if (v > 0 && v < 0.01) return `$${v.toFixed(4)}`;
  return new Intl.NumberFormat("en", { style: "currency", currency: "USD", minimumFractionDigits: 2 }).format(v);
}

export function duration(ms?: number | null): string {
  const v = ms ?? 0;
  if (v < 1000) return `${v} ms`;
  if (v < 60_000) return `${(v / 1000).toFixed(1)} s`;
  return `${Math.floor(v / 60_000)}m ${Math.round((v % 60_000) / 1000)}s`;
}

export function shortId(id?: string | null): string {
  if (!id) return "—";
  const [prefix, rest] = id.includes("_") ? [id.slice(0, id.indexOf("_") + 1), id.slice(id.indexOf("_") + 1)] : ["", id];
  return rest.length > 8 ? `${prefix}${rest.slice(0, 8)}` : id;
}

export function initials(nameOrEmail: string): string {
  const base = nameOrEmail.includes("@") ? nameOrEmail.split("@")[0] : nameOrEmail;
  const parts = base.split(/[\s._-]+/).filter(Boolean);
  return ((parts[0]?.[0] ?? "?") + (parts[1]?.[0] ?? "")).toUpperCase();
}

export const HARNESS_LABEL: Record<string, string> = {
  "claude-agent-sdk": "Claude Agent SDK",
  "openai-agents-sdk": "OpenAI Agents SDK",
  pi: "Pi (OSS models)",
  "antigravity-sdk": "Antigravity SDK (Gemini)",
  "google-adk": "Gemini on yaaf's loop",
  demo: "Demo (no API key)",
};

/**
 * Fallback model suggestions, used until GET /v1/models answers. The control
 * plane's catalog (useModelCatalog) is the source of truth.
 */
export const HARNESS_MODELS: Record<string, string[]> = {
  "claude-agent-sdk": ["claude-sonnet-5-5", "claude-opus-5-5", "claude-haiku-5-5", "claude-fable-5-2"],
  "openai-agents-sdk": ["gpt-6.2-sol", "gpt-6.3-astra", "gpt-6-luna"],
  pi: ["qwen2.5-coder:32b", "llama3.3:70b", "deepseek-r1:70b"],
  "antigravity-sdk": ["gemini-4-neon", "gemini-4-carbon", "gemini-4-hydrogen", "gemini-helium"],
  "google-adk": ["gemini-3.8-flash", "gemini-3.5-flash-lite", "gemini-3.1-pro-preview"],
  demo: ["demo"],
};

export const HARNESS_DEFAULT_MODEL: Record<string, string> = {
  "claude-agent-sdk": "claude-sonnet-5-5",
  "openai-agents-sdk": "gpt-6.2-sol",
  pi: "qwen2.5-coder:32b",
  "antigravity-sdk": "gemini-4-neon",
  "google-adk": "gemini-3.8-flash",
  demo: "demo",
};

/** Harness identity colours come from the kit (one source for Studio and @yaaf-ai/react). */
export { HARNESS_COLOR, HARNESS_COLOR_FALLBACK, harnessAccentColor } from "@yaaf-ai/react";

/** Categorical chart palette, assigned in fixed order (see studio.css). Series 8+ fold into "Other". */
export const DATA_PALETTE = [1, 2, 3, 4, 5, 6, 7].map((n) => `var(--yaaf-series-${n})`);
export const OTHER_COLOR = "var(--yaaf-series-other)";
