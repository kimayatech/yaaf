/** What the control plane tells Studio before anyone signs in. Every field is a setting of whoever runs it. */
export interface StudioConfig {
  posthog?: { key: string; host: string };
  termsUrl?: string;
  privacyUrl?: string;
}

async function load(): Promise<StudioConfig> {
  try {
    const res = await fetch("/studio-config.json");
    // Without a control plane in front (vite preview), this path answers with index.html.
    if (!res.ok || !res.headers.get("content-type")?.includes("json")) return {};
    return (await res.json()) as StudioConfig;
  } catch {
    return {};
  }
}

let loaded: Promise<StudioConfig> | undefined;

/** Fetched once. Resolves to an empty object when there are no settings. */
export function studioConfig(): Promise<StudioConfig> {
  return (loaded ??= load());
}
