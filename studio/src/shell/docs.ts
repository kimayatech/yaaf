// Developer documentation links shown in Studio. They point at the docs in the
// repository so they always match the code.
const REPO = "https://github.com/kimayatech/yaaf/blob/main";

export const DOCS = {
  gettingStarted: `${REPO}/docs/getting-started.md`,
  openapi: `${REPO}/docs/openapi.yaml`,
  events: `${REPO}/docs/events.md`,
  webhooks: `${REPO}/docs/events.md#webhooks`,
  agentSpec: `${REPO}/docs/agent-spec.md`,
  selfHosting: `${REPO}/docs/self-hosting.md`,
  clusterKeys: `${REPO}/docs/self-hosting.md#byoc-clusters`,
  vertex: `${REPO}/docs/vertex-ai.md`,
  react: `${REPO}/ui-kit/README.md`,
  python: `${REPO}/clients/python/README.md`,
  embedExample: `${REPO}/examples/embed-quickstart`,
} as const;
