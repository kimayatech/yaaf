import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { build } from "esbuild";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const rootDir = path.resolve(__dirname, "..");

const css = [
  fs.readFileSync(path.join(rootDir, "src/styles/tokens.css"), "utf8"),
  fs.readFileSync(path.join(rootDir, "src/styles/yaaf.css"), "utf8"),
].join("\n");

fs.mkdirSync(path.join(rootDir, "dist"), { recursive: true });

await build({
  entryPoints: [path.join(rootDir, "src/widget.tsx")],
  bundle: true,
  minify: true,
  format: "iife",
  platform: "browser",
  target: ["es2020"],
  outfile: path.join(rootDir, "dist/widget.iife.js"),
  define: {
    "process.env.NODE_ENV": '"production"',
    "window.__YAAF_WIDGET_CSS__": JSON.stringify(css),
  },
});

console.log("Built dist/widget.iife.js");
