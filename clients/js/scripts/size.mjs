// Fails when the browser entry grows past its limit.
import { gzipSync } from "node:zlib";
import { fileURLToPath } from "node:url";
import { build } from "esbuild";

const LIMIT = 10_000;
const out = await build({
  entryPoints: [fileURLToPath(new URL("../dist/index.js", import.meta.url))],
  bundle: true,
  minify: true,
  format: "esm",
  target: "es2021",
  write: false,
});
const size = gzipSync(out.outputFiles[0].contents).length;
console.log(`@yaaf-ai/client: ${size} bytes gzipped (limit ${LIMIT})`);
if (size > LIMIT) process.exit(1);
