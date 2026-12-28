// Fails if a link or #anchor between pages of the built docs leads nowhere.
import { existsSync, readFileSync, readdirSync, statSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { BASE } from "../site.mjs";

const dist = join(dirname(fileURLToPath(import.meta.url)), "../dist");
const pages = readdirSync(dist, { recursive: true }).filter((f) => f.endsWith(".html"));
const html = new Map(pages.map((f) => [f, readFileSync(join(dist, f), "utf8")]));
const ids = new Map([...html].map(([f, text]) => [f, new Set([...text.matchAll(/\sid="([^"]+)"/g)].map((m) => m[1]))]));
const broken = new Set();
let checked = 0;

for (const [page, text] of html) {
  const here = `${BASE}/${page.replace(/index\.html$/, "")}`;
  for (const [, raw] of text.matchAll(/\s(?:href|src)="([^"]*)"/g)) {
    const target = raw.replaceAll("&amp;", "&").replaceAll("&#38;", "&");
    if (/^(https?:|mailto:|data:|\/\/)/.test(target)) continue;
    const url = new URL(target, `http://site${here}`);
    checked++;
    const path = decodeURIComponent(url.pathname);
    if (!path.startsWith(`${BASE}/`)) {
      broken.add(`${page}: ${target} is outside ${BASE}/`);
      continue;
    }
    const file = path.slice(BASE.length + 1);
    const hit = [file, join(file, "index.html"), `${file}.html`].find((f) => f && existsSync(join(dist, f)) && statSync(join(dist, f)).isFile());
    if (!hit) broken.add(`${page}: ${target}`);
    else if (url.hash && ids.has(hit) && !ids.get(hit).has(decodeURIComponent(url.hash.slice(1)))) broken.add(`${page}: ${target} (no such anchor)`);
  }
}
if (broken.size) {
  console.error([...broken].join("\n"));
  console.error(`${broken.size} broken links`);
  process.exit(1);
}
console.log(`${pages.length} pages, ${checked} internal links, none broken.`);
