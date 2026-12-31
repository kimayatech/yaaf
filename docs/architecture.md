# yaaf architecture

Model providers put a lot of work into their own agent harnesses: prompting, tool formats, context compaction, caching and error recovery. yaaf runs the native harness for each model instead of one generic loop, and adds the parts that shouldn't change when the model does: the agent definition, tools, end-user sign-in, memory, approvals, UI and deployment.

For field and endpoint details, see the [agent spec](agent-spec.md), the [API](openapi.yaml), [events and webhooks](events.md) and [self-hosting](self-hosting.md).

## Overview

yaaf has two planes. The **control plane** stores agents, threads, credentials and settings, and serves the API and Studio. The **agent plane** runs the harnesses. By default the agent plane is embedded in the control plane process. It can also run as a separate `yaaf-dataplane` process in another network (bring your own cloud, or BYOC).

```mermaid
flowchart TB
    subgraph Clients["Clients"]
        Studio["Studio"]
        ChatKit["Your app\n(@yaaf-ai/react or widget)"]
        SlackTeams["Slack and Teams"]
        API["API, CLI, Python client"]
    end

    subgraph CP["Control plane (Go)"]
        APIGW["API and auth\n(API keys, SSO, end-user tokens)"]
        Registry["Agent registry\n(versions, environments)"]
        Runs["Threads, runs and approvals"]
        Vault["Vault\n(model keys, OAuth tokens)"]
        ChanGW["Channel gateway"]
        Jobs["Jobs and schedules"]
        Fleet["Fleet manager"]
        Obs["Audit, usage, OTel export"]
    end

    subgraph State["Storage"]
        PG[("Postgres + pgvector\nor local files")]
        Redis[("Redis\noptional")]
        Obj[("S3 / MinIO\noptional")]
    end

    subgraph DP["Agent plane (Go)"]
        Driver["Runtime driver"]
        LLMProxy["LLM proxy\n(adds model keys)"]
        MCPProxy["MCP proxy\n(adds tool credentials,\nmemory, workspace, delegation)"]
        subgraph Sandbox["Worker, one per turn"]
            Shim["Harness worker\n(NDJSON over stdio)"]
            Harness["Native harness SDK"]
        end
    end

    Studio --> APIGW
    ChatKit --> APIGW
    API --> APIGW
    SlackTeams --> ChanGW
    APIGW --> Registry
    APIGW --> Runs
    APIGW --> Vault
    ChanGW --> Runs
    Jobs --> Runs
    Runs --> PG
    Runs --> Redis
    Runs --> Fleet
    Fleet <== "HTTPS + SSE, dialed out by the agent plane" ==> Driver
    Driver --> Shim
    Driver --> Obj
    Shim --> Harness
    Harness --> LLMProxy
    Harness --> MCPProxy
    MCPProxy --> Vault
    LLMProxy --> Models["Model providers"]
    MCPProxy --> Tools["MCP servers"]
```

Three properties shape the design:

- Workers hold no long-lived secrets. A worker gets a session token that works only against the two local proxies. The proxies add the real model key or OAuth token on the way out. The one exception is opt-in Vertex AI authentication for the Antigravity harness.
- BYOC needs no inbound ports. A remote agent plane dials out to the control plane over HTTPS, optionally with mutual TLS, and receives work over server-sent events.
- Each harness runs in its own language. Workers are small TypeScript or Python programs around the provider's SDK, and everything else is Go.

## Agents and versions

An agent is a JSON document (`yaaf.dev/v1alpha1`) that names a harness and model and describes instructions, tools and policies. Each published change creates an immutable version. Environments (`dev` and `prod`) point at versions, so promoting or rolling back moves a pointer. Studio, the CLI and the API all edit the same document.

## Harness workers

The agent plane starts a worker, sends one `start_run` command and reads events back, one JSON object per line. This is the `yaaf.worker.v1` protocol, defined in [`protocol/`](../protocol). The commands are `start_run`, `approval_decision`, `auth_completed` and `cancel_run`. The events cover:

- **The run:** `run.started`, `run.completed`, `run.failed`, `handoff.applied`, `usage.metrics`
- **Output:** `message.delta`, `message.completed`, `reasoning.delta`, `artifact.created`
- **Tools:** `tool.call.started`, `tool.call.result`, `policy.warning`, `policy.blocked`
- **Pauses:** `interrupt.approval_required`, `interrupt.auth_required` and their `_resolved` events
- **Delegation:** `subagent.spawned`, `subagent.event`

Tools reach every harness the same way, as MCP servers behind the MCP proxy. That includes yaaf's own memory, workspace and delegation tools, so nothing has to be translated per harness.

### Switching harness mid-thread

The control plane keeps its own log of every thread, independent of any harness.

If the harness is the same as last turn, the worker resumes from its native session state, saved with the thread. If it's different, the new worker gets a handoff built from the thread log, and the thread's workspace files stay in place.

A Claude session that missed part of the thread, such as a failed turn, isn't resumed; a new one gets the thread's messages. Harnesses that don't resume a session get them with every turn. A turn gets the latest 100 KB of them at most, so a long thread doesn't outgrow the model's context. The full thread stays in the log and in Studio.

## Runtime drivers

A driver decides where a worker runs. All drivers implement one Go interface in [`runtime/drivers`](../runtime/drivers):

```go
type RuntimeDriver interface {
	Name() string
	ExecuteTurn(ctx context.Context, cmd protocol.StartRunCommand, onEvent func(protocol.CanonicalEvent)) error
}
```

| Driver | Where a turn runs |
| --- | --- |
| `process` | A child process next to the agent plane. No sandbox. |
| `docker` | A container per turn |
| `gke-gvisor` | A gVisor-sandboxed Kubernetes pod per turn, with an optional warm pool. A `NetworkPolicy` limits the pod to the two proxies. |
| `kubernetes` | The same pods, for clusters without gVisor |
| `vertex-agent-engine` | Vertex AI Agent Engine, in containers that hold yaaf's workers and call back to the proxies over HTTPS |
| `bedrock-agentcore`, `azure-foundry` | The cloud provider's managed agent runtime |

[Self-hosting](self-hosting.md#runtime-drivers) covers how to choose and configure one.

An agent can name a sandbox environment (`runtime.sandboxEnvironment`), which sets the image, the packages and the size of its container or pod. That sandbox has no route out except yaaf's proxies, and the agent plane lets it reach the hosts that the environment allows.

An agent or a thread can have [Git repositories](../docs-site/guides/git-repositories.md). `yaaf-sandbox`, which starts the worker, clones them into the workspace through a Git proxy on the agent plane. The proxy adds the credential from the workspace's Git access and refuses pushes to branches that the agent may not write.

## Storage

| Store | Holds | Without it |
| --- | --- | --- |
| Postgres with `pgvector` | Agents, threads, runs, memory, jobs, encrypted credentials, audit and usage | Local files, one replica only |
| Redis | What instances tell each other: live events, turn locks and limits, approvals, which instance a connected cluster and a running turn are on, and requests for turns on another instance. Nothing in it needs to survive a restart. | Fine for one replica |
| S3 or MinIO | Workspace and native session snapshots | Kept in Postgres when Redis is configured too, otherwise on the agent plane's disk |

Credentials are encrypted with AES-256-GCM, under a configured secret or a cloud KMS key.

## Connecting an end user's account

When a tool needs an end user's own account, the run pauses, the user connects it, and the same turn continues. The token never reaches the worker.

```mermaid
sequenceDiagram
    participant U as End User (Web / Slack / Teams)
    participant CP as Control Plane & Auth Vault
    participant Proxy as Data Plane MCP Proxy
    participant Worker as Sandboxed Harness Worker

    U->>CP: "Summarize my unread emails from Acme"
    CP->>Worker: start_run
    Worker->>Proxy: MCP call gmail.search("from:acme")
    Proxy->>CP: Request short-lived Google token for user_id
    CP-->>Proxy: 401 AUTH_REQUIRED (connect_url, provider="google")
    Proxy-->>Worker: Structured MCP AuthRequired error
    Worker->>CP: Emit interrupt.auth_required (run paused)
    CP->>U: Render inline "Connect Google" card
    U->>CP: Confirms on yaaf's page, then completes OAuth2 consent flow
    CP->>CP: Encrypt & store refresh token
    CP->>Worker: auth_completed, turn resumes
    Worker->>Proxy: Retry MCP call gmail.search("from:acme")
    Proxy->>CP: Fetch scoped short-lived access token
    Proxy->>Proxy: Call Gmail API with token (never enters sandbox)
    Proxy-->>Worker: Tool result (email summaries)
    Worker-->>U: Streamed final answer
```

## Embedding and channels

- **Web:** your server mints a short-lived end-user token, and `<YaafChat>` from [`@yaaf-ai/react`](../ui-kit/README.md) or the script widget talks to the API with it. A token reaches only that user's own threads.
- **Slack and Teams:** each workspace connects its own apps. The channel gateway maps conversations to threads and shows approvals and account connections as native cards.
- **Long-running work:** a run of an agent with `runtime.longRunning` outlives its sandbox and the server that started it, takes messages while it works, and can last for hours.
- **Background work:** start runs from the API, on a cron schedule, or from another agent, and get results by webhook.

## Repository layout

| Path | Contents |
| --- | --- |
| `spec/`, `protocol/` | Agent spec and worker protocol |
| `runtime/` | Agent plane: drivers, proxies, workspaces and the `yaaf-dataplane` binary |
| `workers/` | One worker per harness, plus the shared TypeScript worker SDK |
| `control-plane/` | API server, registry, vault, channels, fleet and governance |
| `studio/` | Web console |
| `clients/js/` | `@yaaf-ai/client`, the JavaScript SDK that the React components are built on |
| `ui-kit/` | `@yaaf-ai/react` and the chat widget |
| `cli/`, `clients/python/` | `yaaf` CLI and Python client |
| `deploy/`, `examples/`, `e2e/` | Images and Helm chart, sample apps, end-to-end tests |

`control-plane/` and `studio/` use the Business Source License 1.1, and everything else uses Apache 2.0. See [LICENSING.md](../LICENSING.md).
