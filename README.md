<picture>
  <source media="(prefers-color-scheme: dark)" srcset="brand/logo-dark.svg">
  <img src="brand/logo-light.svg" alt="yaaf" height="64">
</picture>

# yaaf: yet another agent framework

**[yaaf.ai](https://yaaf.ai)** · [Documentation](https://yaaf.ai/docs/)

yaaf is an open source agent platform. Use it on [yaaf Cloud](https://app.yaaf.ai), where the control plane runs for you, or host all of it yourself. Stop reinventing the harness: yaaf runs each model on the best one for it, which is the Claude Agent SDK for Claude, the OpenAI Agents SDK for OpenAI models, Google's Antigravity SDK for Gemini and Pi for open models. A second Gemini harness, `google-adk`, runs yaaf's own agent loop ([details](docs/self-hosting.md#google-harnesses)).

You define an agent once. Its MCP tools, memory, users' connected accounts, approvals, chat UI, Slack and Teams channels and deployment setup stay the same when you switch to another model and its harness, even in the middle of a conversation. Agents never hold your users' OAuth tokens.

> **Alpha.** The current release is `0.2.0-alpha.4`. The API, the agent spec and stored data may change between releases, so pin versions and don't rely on it for production yet. Automated tests run every harness against simulated model APIs, and nightly tests run them with real models. The AWS, Google Cloud and Azure runtime drivers are tested only against simulators.

## What's in this repository

| Component | Path | What it is | License |
| :--- | :--- | :--- | :--- |
| Agent spec | `spec/` | JSON Schema with Go and TypeScript types | Apache 2.0 |
| Worker and event protocol | `protocol/` | `yaaf.worker.v1`: NDJSON and SSE, for workers in any language | Apache 2.0 |
| Agent plane and drivers | `runtime/` | Go. Runs the workers, and the LLM and MCP proxies that keep keys away from them. | Apache 2.0 |
| Harness workers | `workers/` | TypeScript (`claude-agent-sdk`, `openai-agents-sdk`, `pi`) and Python (`google-adk`, `antigravity-sdk`) | Apache 2.0 |
| JavaScript SDK | `clients/js/` | `@yaaf-ai/client`: sessions, streaming, approvals and in-app actions for any web app, without UI or dependencies | Apache 2.0 |
| Chat components | `ui-kit/` | `@yaaf-ai/react`, themed with `--yaaf-*` CSS variables, and a floating `<script>` widget (`/yaaf-widget.js`) | Apache 2.0 |
| CLI | `cli/` | Go. `yaaf dev`, `yaaf validate` and more | Apache 2.0 |
| Control plane | `control-plane/` | Go. The API server, agent registry, vault, channels and schedules | BSL 1.1 |
| Studio | `studio/` | The web console, in React, Vite and Tailwind v4 | BSL 1.1 |
| End-to-end tests | `e2e/` | Full-stack tests in Go, and browser tests with Playwright in Chromium | Apache 2.0 |

The agent plane can run turns as local processes, in Docker, in GKE pods with gVisor and a warm pool, or on AWS Bedrock AgentCore, Google's Vertex AI Agent Engine and Azure AI Foundry. It can also run in your own network and dial out to the control plane (bring your own cloud, or BYOC). It provides memory with `pgvector` semantic search, delegation between agents, and workspace snapshots.

The control plane covers:

- versioned agents, and its own record of every thread
- a vault encrypted with AES-256-GCM, with Cloud KMS envelope encryption and key rotation, and starter templates for OAuth providers
- cron schedules and a job queue, both durable
- Slack over HTTP or Socket Mode, and Teams with RS256 JWKS verification
- management of BYOC clusters
- roles, an audit log and usage metering
- Postgres with `pgvector` for storage, and Redis for rate limits across replicas

In Studio you can:

- build, test, version and deploy agents, compare harnesses, and see each agent's threads, runs, usage and settings
- jump anywhere with the ⌘K palette
- add MCP servers to a catalog and discover their tools live
- set tool rules by pattern (`allow`, `warn`, `approve` or `block`) and try them in a simulator
- deploy clusters with a wizard, either in your own cloud or run by the control plane on Kubernetes or a cloud provider
- read run traces, usage and cost, and the audit log
- manage members and roles, SSO (OIDC and SAML), SCIM provisioning and API keys

[Architecture](docs/architecture.md) explains how the parts work together. See also [LICENSING.md](LICENSING.md) and [SECURITY.md](SECURITY.md).

## Quick start

```bash
docker run --rm -p 127.0.0.1:8080:8080 -v yaaf-data:/data ghcr.io/kimayatech/yaaf-controlplane:0.2.0-alpha.4
```

Then open http://127.0.0.1:8080. [Getting started](docs/getting-started.md) takes you from there to an agent embedded in your app.

- [Self-hosting](docs/self-hosting.md) covers authentication, storage and clusters.
- The [agent spec reference](docs/agent-spec.md) lists every field.
- The [OpenAPI spec](docs/openapi.yaml) and [events and webhooks](docs/events.md) cover the API.

Clients: [JavaScript](clients/js/README.md) for any web app and, from `@yaaf-ai/client/server`, your backend, TypeScript for the whole API (`YaafClient` in [`@yaaf-ai/react`](ui-kit/README.md)), [Python](clients/python), and the `yaaf` CLI (`yaaf init`, `push`, `chat`, `promote`, `logs`).

### Develop yaaf

```bash
npm install && make build        # Go binaries (bin/) and TypeScript packages
./bin/yaaf dev                   # control plane + Studio on http://127.0.0.1:8080
make test && make test-e2e       # Go unit and end-to-end suites
make test-browser                # Playwright against Studio and @yaaf-ai/react
make site                        # the documentation site, in docs-site/dist

# Studio with seeded data and simulated model providers
CGO_ENABLED=0 go run -buildvcs=false ./e2e/cmd/e2e-server -addr 127.0.0.1:8080 -repo-root .
```

### First run: model keys and the demo harness

Studio's Home page walks you through setup: connect a model, create an agent, get a first reply, give it a tool, promote it to prod, embed it. Add a provider key under **Integrations → Model providers** (stored encrypted in the vault), or set `ANTHROPIC_API_KEY`, `OPENAI_API_KEY` or `GEMINI_API_KEY` on `yaaf-controlplane`. `GET /v1/models` lists each harness with its suggested models and whether it is ready to run.

No key yet? New agents in Studio start on the **Demo** harness (`"harness": "demo"`, `"model": "demo"`). It replies with scripted text and needs no model, so you can try threads, traces and the embedded chat first, then switch harness later without losing the thread.

New agents start on `dev` only. Which version a turn runs depends on who sends it:

- **End users** (an end-user token from `POST /v1/auth/end-user-token`) run the version deployed to `prod`. Mint the token with `"environment": "dev"` to point an embed at the dev deployment while you build.
- **Slack and Teams channels** run the `prod` deployment.
- **Developers** (Studio's Test tab, API keys) run the latest version, unless the request names an `"environment"`.

Until you promote a version to `prod`, prod requests get a 409 that says so.

### Run the live Anthropic test

Put a valid Anthropic API key in `.secrets/anthropic-key` (gitignored) or export `ANTHROPIC_API_KEY`, then run:

```bash
YAAF_LIVE_TESTS=1 CGO_ENABLED=0 go test -v -run TestE2E_LiveAnthropicRealAPI ./e2e/...
```

### Connect an agent plane in your own cloud

Run `yaaf-dataplane` (Apache 2.0) inside your own VPC or cluster. It dials out to your control plane, so it needs no inbound ports:

```bash
./bin/yaaf-dataplane \
  -control-plane https://control-plane.example.com \
  -cluster-id byoc-gke-us-east \
  -region us-east-1 \
  -driver gke-gvisor \
  -token "$YAAF_CLUSTER_TOKEN"
```

### Deploy with Docker and Helm (GKE and gVisor)

- Local Postgres (`pgvector`), Redis, and MinIO: `docker compose -f deploy/docker-compose.yml up -d` (Postgres and MinIO listen on 127.0.0.1; Redis stays inside the compose network unless you uncomment its loopback port)
- Container images: [deploy/Dockerfile.controlplane](deploy/Dockerfile.controlplane) and [deploy/Dockerfile.dataplane](deploy/Dockerfile.dataplane)
- Control plane Helm chart, with an egress-isolation `NetworkPolicy` for GKE + gVisor sandboxes: [deploy/helm/yaaf/](deploy/helm/yaaf/)
- Helm chart for an agent plane that joins an existing control plane: [deploy/helm/yaaf-dataplane/](deploy/helm/yaaf-dataplane/)
- Embed an agent in your app, end to end: [examples/embed-quickstart](examples/embed-quickstart)
- An agent on your own API, with each user's data kept apart: [examples/starter](examples/starter)

## Studio sign-in and roles

Studio runs in local development mode (everyone is an admin) unless authentication is enforced. To require sign-in, configure OIDC SSO in **Settings → Authentication**, or set these environment variables on `yaaf-controlplane`:

| Variable | Purpose |
| --- | --- |
| `YAAF_ENFORCE_AUTH=1` | Require an SSO session or API key for Studio and the API |
| `YAAF_OIDC_ISSUER`, `YAAF_OIDC_CLIENT_ID`, `YAAF_OIDC_CLIENT_SECRET` | OpenID Connect provider (redirect URI: `<studio-origin>/v1/auth/sso/callback`) |
| `YAAF_SSO_DOMAINS`, `YAAF_SSO_DEFAULT_ROLE` | Verified email domains that may join, and their starting role |
| `YAAF_SSO_OPEN_SIGNUP=1` | Let anyone sign up for their own isolated organization. Read [Open signup](docs/self-hosting.md#open-signup) first |
| `YAAF_ADMIN_API_KEY` | Bootstrap admin key for automation |
| `YAAF_VAULT_SECRET` | Master key for stored provider keys and connections. Required when authentication is enforced |
| `YAAF_WORKSPACE_NAME` | Display name of the workspace |

Roles are `admin` (members, SSO/SAML/SCIM, API keys, MCP catalog and tool governance, fleet cluster deployments, production promotions, audit), `developer` (build, test, publish) and `viewer` (read-only). You can set up OIDC SSO, SP-initiated SAML 2.0 SSO and SCIM 2.0 user provisioning in **Settings → Authentication**. Serve the built console from the control plane with `-studio-dir studio/dist`.

### Workspaces and shared settings

One control plane can serve several workspaces (tenants). Agents, threads, runs, members, API keys, model provider keys, the MCP server catalog, workspace secrets, Slack and Teams apps, OAuth apps, tool governance rules and Fleet clusters belong to a workspace. The server's own sign-in and the embedded cluster belong to the control plane, and only admins of the home workspace can change them. OAuth apps registered in the home workspace can be used by every workspace. An organization that people created by [signing up](docs/self-hosting.md#open-signup) can set up [its own SSO and SCIM](docs-site/guides/single-sign-on.md) for the email domains it has verified.

Agents can use their workspace's catalog MCP servers, but a custom MCP server on an agent cannot authenticate with a workspace secret. A per-agent provider base URL that differs from the configured one runs without the workspace key. A workspace can only be deleted once it has no agents, members, API keys, webhooks or clusters left; its secrets, memories and end-user connections are then deleted with it.

BYOC agent planes authenticate with the scoped join token from **Fleet → Deploy cluster**. Each token can only act for its own cluster's runs. A shared `YAAF_CLUSTER_TOKEN` on the control plane accepts any cluster and is meant for single-cluster setups.
