// Every page of the docs site except the API reference, which is generated from
// docs/openapi.yaml. `label` replaces the title in the sidebar. `source` is relative to the repository root. The build
// fails if a file in docs-site/guides is missing here.
export const PAGES = [
  { source: "docs-site/guides/introduction.mdx", slug: "index", label: "Introduction", description: "What yaaf is, how its pieces fit together and where to start." },
  { source: "docs/getting-started.md", slug: "getting-started", description: "Run yaaf, create an agent and embed it in your app." },
  { source: "docs-site/guides/concepts.md", slug: "concepts", description: "Agents, versions, environments, threads, runs, harnesses and workspaces." },

  { source: "docs-site/guides/harnesses.md", slug: "guides/harnesses", description: "Choose a harness and model, and switch between them on the same thread." },
  { source: "docs-site/guides/tools.md", slug: "guides/tools", description: "Connect MCP servers and turn on memory, files and delegation." },
  { source: "docs-site/guides/tool-rules.mdx", slug: "guides/tool-rules", description: "Allow, warn, ask for approval or block, by tool name." },
  { source: "docs-site/guides/sandbox-environments.md", slug: "guides/sandbox-environments", description: "Choose the image, packages, size and network of the machine an agent works in." },
  { source: "docs-site/guides/git-repositories.md", slug: "guides/git-repositories", description: "Let an agent clone your repositories, run their tests and push branches, without giving it the credential." },
  { source: "docs-site/guides/user-accounts.md", slug: "guides/user-accounts", description: "Let an agent act with each end user's own OAuth account." },
  { source: "docs-site/guides/evals.md", slug: "guides/evals", description: "Compare versions, harnesses and models on a test set before you promote." },
  { source: "docs-site/guides/bundles.md", slug: "guides/bundles", description: "Describe agents, tool servers and schedules in one document and apply it to a workspace in one call." },

  { source: "docs-site/guides/your-api.mdx", slug: "guides/your-api", description: "A tutorial: an agent that reads and changes a signed-in user's data through your own API." },
  { source: "docs-site/guides/embed.mdx", slug: "guides/embed", description: "Add an agent chat to your product with React, a script tag or your own interface." },
  { source: "docs-site/guides/customer-accounts.md", slug: "guides/customer-accounts", description: "Give each of your customers their own data, limits and usage, and delete one when they leave." },
  { source: "docs-site/guides/single-sign-on.md", slug: "guides/single-sign-on", description: "Sign your organization in with its own identity provider." },
  { source: "docs-site/guides/channels.md", slug: "guides/channels", description: "Answer in Slack and Microsoft Teams." },
  { source: "docs-site/guides/ai-apps.md", slug: "guides/ai-apps", description: "Set up yaaf and create, test and publish agents from an AI app over MCP." },
  { source: "docs-site/guides/background-runs.mdx", slug: "guides/background-runs", description: "Start runs from your backend or on a schedule, and get results by webhook." },
  { source: "docs-site/guides/triggers.mdx", slug: "guides/triggers", description: "Start an agent when another service sends an event." },
  { source: "docs-site/guides/knowledge.md", slug: "guides/knowledge", description: "Give agents documents to search, and limit them to a customer account or a repository." },
  { source: "docs-site/guides/work.md", slug: "guides/work", description: "Let a lead agent split work into tasks for other agents, and follow all of it in one record." },
  { source: "docs-site/guides/production.mdx", slug: "guides/production", description: "What to check before real users reach an agent, on yaaf Cloud or your own server." },
  { source: "docs-site/guides/traces.md", slug: "guides/traces", description: "Send a trace of every run to your own OpenTelemetry collector or tracing service." },

  { source: "docs/self-hosting.md", slug: "self-hosting", label: "Self-hosting", description: "Authentication, storage, runtime drivers, clusters, Kubernetes and upgrades." },
  { source: "docs/vertex-ai.md", slug: "vertex-ai", label: "Vertex AI", description: "Set up Google Cloud to run agents on Vertex AI Agent Engine and call Gemini through Vertex AI." },
  { source: "docs/architecture.md", slug: "architecture", label: "Architecture", description: "How the control plane, agent plane and harness workers fit together." },

  { source: "docs/agent-spec.md", slug: "reference/agent-spec", label: "Agent spec", description: "Every field of an agent." },
  { source: "docs-site/guides/limits.md", slug: "reference/limits", description: "Every limit yaaf enforces, what happens when it is reached and which you can change." },
  { source: "docs/events.md", slug: "reference/events", label: "Events and webhooks", description: "The event stream, its payloads and signed webhooks." },
  { source: "docs-site/guides/cli.md", slug: "reference/cli", description: "Commands and flags of the yaaf command line tool." },
  { source: "clients/js/README.md", slug: "reference/javascript", label: "JavaScript SDK", description: "Sessions, state, streaming and in-app actions for any web app, with your own interface." },
  { source: "ui-kit/README.md", slug: "reference/react", description: "Components, hooks and the TypeScript client in @yaaf-ai/react." },
  { source: "clients/python/README.md", slug: "reference/python", label: "Python client", description: "The dependency-free Python client." },
];

/** Sources published on the site at a fixed address without being a Markdown page. */
export const OTHER = { "docs/openapi.yaml": "api" };
