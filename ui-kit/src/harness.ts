/**
 * Harness identity colours: the single source for @yaaf-ai/react and yaaf Studio.
 * Values are token references, so they follow the active theme. Data colours
 * only (dots, badges, chart series), never chrome.
 *
 * The same mapping exists in CSS as [data-yaaf-harness="..."] in yaaf.css;
 * keep the two in sync when adding a harness.
 */
export const HARNESS_COLOR: Record<string, string> = Object.freeze({
  "claude-agent-sdk": "var(--yaaf-harness-claude)",
  "openai-agents-sdk": "var(--yaaf-harness-openai)",
  pi: "var(--yaaf-harness-pi)",
  "google-adk": "var(--yaaf-harness-adk)",
  "antigravity-sdk": "var(--yaaf-harness-adk)",
  demo: "var(--yaaf-text-muted)",
});

/** Colour used for an unknown or missing harness. */
export const HARNESS_COLOR_FALLBACK = "var(--yaaf-accent)";

export function harnessAccentColor(harness?: string): string {
  return (harness && HARNESS_COLOR[harness]) || HARNESS_COLOR_FALLBACK;
}
