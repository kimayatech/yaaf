import { defineConfig } from "@playwright/test";
import * as path from "node:path";

// With YAAF_LIVE_TESTS=1 only the live spec runs, on real models and their keys.
const live = process.env.YAAF_LIVE_TESTS === "1";
const repoRoot = path.resolve(import.meta.dirname, "../..");

export default defineConfig({
  testDir: "./tests",
  // The visual spec's baselines were rendered on CI's Linux runner;
  // YAAF_VISUAL=0 leaves it out locally (CI runs it in its own job).
  testIgnore: process.env.YAAF_VISUAL === "0" ? /(visual|live)\.spec\.ts$/ : /live\.spec\.ts$/,
  ...(live && { testMatch: /live\.spec\.ts$/, testIgnore: undefined }),
  timeout: 60_000,
  expect: {
    timeout: live ? 90_000 : 20_000, // a real model's whole turn
  },
  fullyParallel: false,
  workers: 1,
  reporter: "list",
  use: {
    baseURL: "http://127.0.0.1:18080",
    headless: true,
    viewport: { width: 1440, height: 900 },
  },
  webServer: {
    command: `CGO_ENABLED=0 go run ./e2e/cmd/e2e-server -addr 127.0.0.1:18080 -repo-root "${repoRoot}"`,
    cwd: repoRoot,
    url: "http://127.0.0.1:18080/healthz",
    reuseExistingServer: false,
    // `go run` compiles the server first. With an empty Go build cache (a new Go
    // version or changed dependencies on CI) that alone takes over 30 seconds.
    timeout: 180_000,
  },
});
