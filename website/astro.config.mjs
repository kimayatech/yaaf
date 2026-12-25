import { defineConfig } from "astro/config";

// SITE_URL is the origin the site is served from and BASE_PATH the folder under
// it ("/" by default, "/yaaf" on a GitHub project page). See README.md.
export default defineConfig({
  site: process.env.SITE_URL || undefined,
  base: process.env.BASE_PATH || "/",
  trailingSlash: "ignore",
});
