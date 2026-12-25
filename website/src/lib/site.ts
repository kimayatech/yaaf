import { readFileSync } from "node:fs";
import { resolve } from "node:path";

const base = import.meta.env.BASE_URL.replace(/\/$/, "");

/** A path on this site, under the configured base path. */
export const href = (path: string) => `${base}${path}`;

const docsRoot = (import.meta.env.PUBLIC_DOCS_URL || href("/docs")).replace(/\/$/, "");
export const docs = (path = "/") => `${docsRoot}${path}`;

/** The hosted yaaf, where anyone can sign up. */
export const APP = "https://app.yaaf.ai";
export const REPO = "https://github.com/kimayatech/yaaf";

// The release the site advertises is the one this checkout builds, so the
// install commands can't fall behind. Builds run from website/.
const source = readFileSync(resolve(process.cwd(), "../runtime/version/version.go"), "utf8");
const match = source.match(/"(\d+\.\d+\.\d+[^"]*)"/);
if (!match) throw new Error("No version found in runtime/version/version.go");
export const VERSION = match[1];
export const PRERELEASE = VERSION.includes("-");
export const NPM_PACKAGE = `@yaaf-ai/react${PRERELEASE ? "@next" : ""}`;
export const DOCKER_RUN = `docker run --rm -p 127.0.0.1:8080:8080 \\
  -v yaaf-data:/data ghcr.io/kimayatech/yaaf-controlplane:${VERSION}`;
