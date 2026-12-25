// Puts the built docs under the built website, as they are served, and fails if
// any internal link or #anchor in either site leads nowhere.
import { cpSync, existsSync, readFileSync, readdirSync, rmSync, statSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const root = join(dirname(fileURLToPath(import.meta.url)), "../..");
const dist = join(root, "website/dist");
const docs = join(root, "docs-site/dist");
for (const dir of [dist, docs]) if (!existsSync(dir)) throw new Error(`${dir} is missing: build both sites first`);
rmSync(join(dist, "docs"), { recursive: true, force: true });
cpSync(docs, join(dist, "docs"), { recursive: true });

const base = (process.env.BASE_PATH ?? "").replace(/\/+$/, "");
const pages = readdirSync(dist, { recursive: true }).filter((f) => f.endsWith(".html"));
const html = new Map(pages.map((f) => [f, readFileSync(join(dist, f), "utf8")]));
const ids = new Map([...html].map(([f, text]) => [f, new Set([...text.matchAll(/\sid="([^"]+)"/g)].map((m) => m[1]))]));
const broken = new Set();
let checked = 0;

for (const [page, text] of html) {
  const here = `${base}/${page.replace(/index\.html$/, "")}`;
  for (const [, raw] of text.matchAll(/\s(?:href|src)="([^"]*)"/g)) {
    const target = raw.replaceAll("&amp;", "&").replaceAll("&#38;", "&");
    if (/^(https?:|mailto:|data:|\/\/)/.test(target)) continue;
    const url = new URL(target, `http://site${here}`);
    checked++;
    const path = decodeURIComponent(url.pathname);
    if (base && !path.startsWith(`${base}/`)) {
      broken.add(`${page}: ${target} is outside ${base}/`);
      continue;
    }
    const file = path.slice(base.length + 1);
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
console.log(`${pages.length} pages, ${checked} internal links, none broken. Serve website/dist.`);
