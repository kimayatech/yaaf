// Documentation links shown in Studio. Page addresses come from
// docs-site/pages.mjs, so update them here when a page moves.
const SITE = "https://yaaf.ai/docs";

export const DOCS = {
  home: `${SITE}/`,
  gettingStarted: `${SITE}/getting-started/`,
  openapi: `${SITE}/api/`,
  events: `${SITE}/reference/events/`,
  webhooks: `${SITE}/reference/events/#webhooks`,
  sandboxEnvironments: `${SITE}/guides/sandbox-environments/`,
  repositories: `${SITE}/guides/git-repositories/`,
  knowledge: `${SITE}/guides/knowledge/`,
  traces: `${SITE}/guides/traces/`,
  agentSpec: `${SITE}/reference/agent-spec/`,
  selfHosting: `${SITE}/self-hosting/`,
  clusterKeys: `${SITE}/self-hosting/#byoc-clusters`,
  connectApps: `${SITE}/self-hosting/#connect-ai-apps-mcp`,
  vertex: `${SITE}/vertex-ai/`,
  customerAccounts: `${SITE}/guides/customer-accounts/`,
  react: `${SITE}/reference/react/`,
  python: `${SITE}/reference/python/`,
  // Example code, which only lives in the repository.
  embedExample: "https://github.com/kimayatech/yaaf/tree/main/examples/embed-quickstart",
} as const;
