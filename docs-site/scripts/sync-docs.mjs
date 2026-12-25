// Builds src/content/docs from the repository's own Markdown, so the site and
// the files on GitHub can't disagree. Links between files become links between
// pages; links to anything not on the site go to GitHub.
import { copyFileSync, existsSync, mkdirSync, readFileSync, readdirSync, rmSync, statSync, writeFileSync } from "node:fs";
import { dirname, extname, join, posix } from "node:path";
import { fileURLToPath } from "node:url";
import { OTHER, PAGES } from "../pages.mjs";
import { BASE } from "../site.mjs";

const site = join(dirname(fileURLToPath(import.meta.url)), "..");
const repo = join(site, "..");
const out = join(site, "src/content/docs");
const GITHUB = "https://github.com/kimayatech/yaaf";

const address = new Map([
  ...PAGES.map((p) => [p.source, p.slug === "index" ? `${BASE}/` : `${BASE}/${p.slug}/`]),
  ...Object.entries(OTHER).map(([source, slug]) => [source, `${BASE}/${slug}/`]),
]);

for (const file of readdirSync(join(site, "guides"))) {
  if (!address.has(`docs-site/guides/${file}`)) throw new Error(`guides/${file} is not listed in pages.mjs`);
}

// Pictures stay where they are and are optimized by Astro, which needs a path
// relative to the generated page.
const isImage = (file) => /\.(webp|png|svg)$/.test(file);

function rewriteLink(target, source, slug) {
  if (/^([a-z]+:|#|\/)/i.test(target)) return target;
  const [path, hash] = target.split("#");
  const file = posix.normalize(posix.join(posix.dirname(source), path)).replace(/\/$/, "");
  const suffix = hash ? `#${hash}` : "";
  if (address.has(file)) return address.get(file) + suffix;
  if (!existsSync(join(repo, file))) throw new Error(`${source} links to ${target}, which doesn't exist`);
  if (isImage(file)) return posix.relative(posix.dirname(posix.join("docs-site/src/content/docs", slug)), file);
  return `${GITHUB}/${statSync(join(repo, file)).isDirectory() ? "tree" : "blob"}/main/${file}${suffix}`;
}

const escapeHtml = (s) => s.replaceAll("&", "&amp;").replaceAll("<", "&lt;").replaceAll(">", "&gt;");

function convert({ source, slug, description, label }) {
  const text = readFileSync(join(repo, source), "utf8");
  const heading = text.match(/^# (.+)\n/m);
  if (!heading) throw new Error(`${source} has no top-level heading`);
  // Split on fenced blocks so code is never rewritten.
  const body = text
    .replace(heading[0], "")
    // A note to maintainers, not to readers.
    .replace(/^This page is generated from .*\n\n/m, "")
    .split(/(^ *```[\s\S]*?^ *```$)/m)
    .map((part) => {
      const diagram = part.match(/^```mermaid\n([\s\S]*?)\n```$/);
      if (diagram) return `<pre class="mermaid">${escapeHtml(diagram[1])}</pre>`;
      if (/^ *```/.test(part)) return part;
      return part
        .replace(/(\]\()([^)\s]+)(\))/g, (_, open, target, close) => open + rewriteLink(target, source, slug) + close)
        .replace(/(\shref=")([^"]+)(")/g, (_, open, target, close) => open + rewriteLink(target, source, slug) + close);
    })
    .join("");
  const front = {
    title: heading[1].replaceAll("`", ""),
    description,
    editUrl: `${GITHUB}/edit/main/${source === "docs/agent-spec.md" ? "spec/schemadoc.go" : source}`,
  };
  if (label) front.sidebar = { label };
  const yaml = Object.entries(front).map(([k, v]) => `${k}: ${JSON.stringify(v)}`).join("\n");
  const file = join(out, `${slug}${extname(source)}`);
  mkdirSync(dirname(file), { recursive: true });
  writeFileSync(file, `---\n${yaml}\n---\n\n${body.trimStart()}`);
}

rmSync(out, { recursive: true, force: true });
PAGES.forEach(convert);

const brand = join(site, "public/brand");
mkdirSync(brand, { recursive: true });
for (const file of ["icon.svg", "icon-180.png", "social-card.png"]) copyFileSync(join(repo, "brand", file), join(brand, file));
