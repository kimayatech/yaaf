// Where the docs are served. SITE_URL is the origin. BASE_PATH is the marketing
// site's folder under it; the docs live in /docs below that unless DOCS_BASE
// says otherwise ("/" for a docs subdomain). WEBSITE_URL is where the logo links.
const trim = (path) => path.replace(/\/+$/, "");

const websiteBase = trim(process.env.BASE_PATH ?? "");
export const BASE = trim(process.env.DOCS_BASE ?? `${websiteBase}/docs`);
export const SITE = process.env.SITE_URL || undefined;
export const WEBSITE = process.env.WEBSITE_URL || `${websiteBase}/`;
