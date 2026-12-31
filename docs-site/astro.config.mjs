import starlight from "@astrojs/starlight";
import { defineConfig } from "astro/config";
import starlightOpenAPI, { openAPISidebarGroups } from "starlight-openapi";
import { BASE, SITE } from "./site.mjs";

export default defineConfig({
  site: SITE,
  base: BASE || "/",
  trailingSlash: "always",
  integrations: [
    starlight({
      title: "yaaf docs",
      description: "Documentation for yaaf, the open source agent platform.",
      logo: { light: "../brand/logo-light.svg", dark: "../brand/logo-dark.svg", replacesTitle: true, alt: "yaaf" },
      favicon: "/brand/icon.svg",
      customCss: ["./src/styles/docs.css"],
      components: { Head: "./src/components/Head.astro", SiteTitle: "./src/components/SiteTitle.astro" },
      social: [{ icon: "github", label: "GitHub", href: "https://github.com/kimayatech/yaaf" }],
      plugins: [
        starlightOpenAPI([{ base: "api", schema: "../docs/openapi.yaml", sidebar: { label: "HTTP API", collapsed: true, operations: { badges: true, labels: "summary" } } }]),
      ],
      sidebar: [
        { label: "Start", items: ["index", "getting-started", "concepts"] },
        { label: "Build an agent", items: ["guides/harnesses", "guides/tools", "guides/tool-rules", "guides/knowledge", "guides/sandbox-environments", "guides/git-repositories", "guides/user-accounts", "guides/evals"] },
        { label: "Reach your users", items: ["guides/your-api", "guides/embed", "guides/customer-accounts", "guides/channels", "guides/background-runs", "guides/triggers", "guides/work", "guides/production"] },
        { label: "Manage your organization", items: ["guides/single-sign-on", "guides/traces"] },
        { label: "Run it yourself", items: ["self-hosting", "vertex-ai", "architecture"] },
        { label: "Reference", items: ["reference/agent-spec", "reference/limits", "reference/events", "reference/cli", "reference/javascript", "reference/react", "reference/python", ...openAPISidebarGroups] },
      ],
    }),
  ],
});
