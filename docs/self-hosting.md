# Self-hosting yaaf

## What runs where

- **Control plane** (`yaaf-controlplane`): the API, Studio, governance, the vault and the run history. By default it also runs the **embedded agent plane**, which starts a harness worker per turn (the `process` driver).
- **Agent plane** (`yaaf-dataplane`): the same runtime as a separate process, for running agents in another network (BYOC). It dials out to the control plane, so it needs no inbound ports.
- **Harness workers**: small Node and Python programs that wrap each native agent SDK. They never see model keys or tool credentials, because the agent plane's LLM and MCP proxies add those.

The `ghcr.io/kimayatech/yaaf-controlplane` image contains all three (control plane, Studio and workers) and runs as a non-root user.

## Before you expose it

Set these on the control plane:

| Variable | Why |
| --- | --- |
| `YAAF_ENFORCE_AUTH=1` | Require an API key or SSO session on every request. Without it, anyone who reaches the port is an admin, and the control plane logs a warning when it listens on a non-loopback address. |
| `YAAF_ADMIN_API_KEY` | A bootstrap admin key, so you can sign in and create members, SSO and API keys. |
| `YAAF_VAULT_SECRET` | Master key for stored model keys, MCP secrets and end users' OAuth tokens. Required when authentication is enforced. Keep it stable: changing it makes stored secrets unreadable. To rotate keys without downtime, set `YAAF_VAULT_KEYS` (comma-separated `v1=<secret>,v2=<secret>`, each secret at least 16 characters) and `YAAF_VAULT_ACTIVE_KEY`, then call `POST /v1/vault/rotate` or use **Settings → Vault key rotation**. To encrypt new secrets with Cloud KMS instead, set `YAAF_KMS_PROVIDER` (`gcp` or `aws`). Rotation doesn't move existing secrets to KMS. |
| `YAAF_JWT_SECRET` | Signs end-user tokens. Without it, tokens stop working when the control plane restarts. |
| `YAAF_PUBLIC_URL` / `-public-url` | The URL users reach, for OAuth callbacks and for [AI apps](#connect-ai-apps-mcp). |

While authentication is off, the control plane refuses requests without a credential when they come from another website, or when they arrive under a public host name it doesn't know. Loopback, IP addresses, container and cluster service names, and the public URL are accepted. To reach an instance without authentication through another name, such as a tunnel, list its origin in `YAAF_ALLOWED_ORIGINS` (comma-separated, for example `https://yaaf.example.com`). This only protects against web pages: anyone who can reach the port directly is still an admin.

Then configure OIDC SSO in **Settings → Authentication** (or with `YAAF_OIDC_*`, see the README).

### Open signup

By default only people you invite, or whose email domain you allow, can sign in. With open signup, anyone your identity provider verifies can sign in to Studio and gets their own organization and workspace, isolated from yours. Turn it on in **Settings → Authentication** or with `YAAF_SSO_OPEN_SIGNUP=1` next to the `YAAF_OIDC_*` variables. People from your allowed domains still join your own workspace.

| Variable | Default | Purpose |
| --- | --- | --- |
| `YAAF_SSO_OPEN_SIGNUP` | off | Let anyone sign up. |
| `YAAF_MAX_WORKSPACES_PER_ORG` | 10 | Workspaces a customer organization can have. 0 is unlimited. |
| `YAAF_MAX_CLUSTERS_PER_ORG` | 10 | Agent planes a customer organization can connect. 0 is unlimited. |
| `YAAF_MAX_TURNS_PER_WORKSPACE` | 2 | Turns each customer workspace can run at once on your built-in cluster. 0 is unlimited. |
| `YAAF_DEFAULT_ORG_LIMITS` | none | More [limits for customer organizations](#limits-for-each-organization), as JSON. |
| `YAAF_MAX_SCHEDULES_PER_WORKSPACE` | 10 | Schedules each customer workspace can have. 0 is unlimited. |
| `YAAF_MIN_SCHEDULE_INTERVAL` | 15m | Shortest time between two runs of a customer's schedule. 0 is unlimited. |
| `YAAF_ALLOW_PROCESS_OPEN_SIGNUP` | off | Allow open signup, and customers' turns, with the `process` driver. Never set it on a server strangers can sign up to. |

- **Run customers' agents off your server.** Customers share your built-in cluster unless they connect their own. We recommend [Vertex AI Agent Engine](vertex-ai.md#share-an-engine-with-customers) for it: `YAAF_DRIVER=vertex-agent-engine`. Use `gke-gvisor` if customers' agents need a shell. With the `process` driver, agents run on your server as the control plane's own user, with no sandbox to contain them. yaaf refuses that combination unless you set `YAAF_ALLOW_PROCESS_OPEN_SIGNUP=1`, and refuses the turns of customers who already signed up, even after you turn signup off. Workspaces you create count as your own and may run there, unless you give them another `orgId`.
- **Emails must be verified.** Open signup can't be combined with accepting unverified emails.
- **Roles are per workspace.** Whoever signs up is the admin of their organization's first workspace, and so of every workspace in the organization. People invited to one workspace have a role there and nowhere else, and an API key works only in its own workspace.
- **Invitations wait for an answer.** Any customer can invite any email address, so while open signup is on nobody joins without accepting. Someone who signs in for the first time chooses between joining and an organization of their own, and gets only the one they choose. People who already have an account see the invitation in Studio.
- **Capacity is shared fairly.** A customer workspace's turns above `YAAF_MAX_TURNS_PER_WORKSPACE` wait for a free one, for up to 10 minutes. When 20 are waiting, new runs get a 429 with `Retry-After`. Agents that one turn delegates to share its place, one at a time. With Redis the limit covers all control-plane instances, otherwise each one counts on its own. Your workspace, and clusters customers connect themselves, have no such limit. On your built-in cluster, a customer's turn is stopped after 30 minutes, even if its `sandboxTimeoutSec` is longer.
- **Customers can use their own identity provider.** An organization that proves it owns an email domain with a DNS record can set up [its own SSO and SCIM](../docs-site/guides/single-sign-on.md) for people on that domain, and require it. The control plane needs outbound DNS to check the record. Your own workspace keeps the server's sign-in settings.
- **Customers connect their own Slack and Teams apps.** Each workspace has its own [webhook addresses](../docs-site/guides/channels.md#webhook-addresses). In customers' workspaces yaaf always verifies Teams requests, against Microsoft's signing keys unless the workspace sets another OpenID metadata URL.
- **Customers use their own model keys.** On the built-in cluster their agents can't call Gemini through Vertex AI, which would use your Google account.
- **Customers can bring their own agent planes** with an install command or cloud credentials of their own. Only you can deploy with a kubeconfig, because Helm then runs on the control plane's network.

To hear about signups, subscribe a [webhook](events.md#webhooks) to `member.signed_up`. yaaf sends no email, so to write to people who are invited, subscribe to `member.invited`.

### Limits for each organization

An admin of your workspace can give a customer organization limits of its own:

```bash
curl -X PUT "$YAAF_URL/v1/organizations/$ORG_ID/limits" \
  -H "X-Yaaf-API-Key: $YAAF_API_KEY" -H "Content-Type: application/json" \
  -d '{"maxClusters": 2, "monthlyBuiltInMinutes": 600}'
```

| Limit | What it caps |
| --- | --- |
| `maxWorkspaces` | Workspaces. |
| `maxMembers` | People across its workspaces, invited ones included. Invitations, its own SSO and SCIM add nobody past it. |
| `maxClusters` | Agent planes it connects. |
| `maxConcurrentTurns` | Turns all its workspaces run at once on your built-in cluster. It replaces `YAAF_MAX_TURNS_PER_WORKSPACE`. |
| `monthlyClusterRuns` | Runs a month on agent planes it connected. A run counts from its start. |
| `monthlyBuiltInMinutes` | Minutes a month its agents run on your built-in cluster. Time spent waiting for an approval doesn't count, though the sandbox stays up meanwhile. |
| `periodAnchor` | The date and time from which the months of the two limits above are counted, such as `2026-01-15T00:00:00Z`. By default they are calendar months in UTC. |

`-1` is unlimited. Each request replaces all of the organization's own limits. One you leave out comes from `YAAF_DEFAULT_ORG_LIMITS`, which takes the same JSON, and then from the variables above. Once a monthly limit is used up, new runs get a 402 until the next month, and turns still waiting for a place fail. Runs under way finish, so minutes can end above the limit. Keep `maxConcurrentTurns` low to bound by how much. Lowering a limit removes nothing the organization already has.

`GET /v1/organizations` lists organizations, and `GET /v1/organizations/{id}/usage` returns what one has used. To let another service of yours do this, create an API key in your workspace with the role `metering`. It can read organizations and their usage and set their limits, and can't reach anything else:

```bash
curl -X POST "$YAAF_URL/v1/api-keys" \
  -H "X-Yaaf-API-Key: $YAAF_API_KEY" -H "Content-Type: application/json" \
  -d '{"name": "limits", "role": "metering"}'
```

### Deleting an organization

An admin of the operator's workspace can delete a customer organization and everything stored for it. To confirm, send the organization's name; `GET /v1/organizations` lists names and ids. This can't be undone.

```bash
curl -X POST "https://yaaf.example.com/v1/organizations/$ORG_ID/delete" \
  -H "X-Yaaf-API-Key: $YAAF_API_KEY" -H "Content-Type: application/json" \
  -d '{"name": "Acme"}'
```

Its members and API keys lose access and its running turns are stopped. Then yaaf deletes its workspaces, agents, conversations, files, runs, evals, secrets, Slack and Teams settings, single sign-on, clusters, usage and audit log. People who also belong to another organization keep that membership. If the answer is a 503, or the server restarts before it answers, the organization is already closed but some data is left: send the same request again.

The operator's audit log keeps one entry with the organization's id, who deleted it and how many workspaces, agents and clusters it had. The ids of what was deleted are kept for a day. A request that was under way during the deletion may still store something, and yaaf looks for that every 5 minutes and deletes it.

yaaf can't delete what it doesn't hold:

- database backups, and old object versions if your bucket keeps them
- traces and logs you sent elsewhere, and events already delivered to webhooks
- files that agents left on a cluster the customer connected with a token
- an agent engine in the customer's Google Cloud project, if yaaf no longer has access to it. The answer names it in `leftEngines`.

Deleting a single agent in Studio also deletes its threads, files, runs, evals and schedules. Its usage and audit entries stay with the workspace. A workspace can also delete [one of its customers or one end user](../docs-site/guides/customer-accounts.md#delete-a-customer-or-a-user).

### Your own account page

If you have a page where customers manage their account with you, Studio can open it from the sidebar and the user menu for the admins of a customer organization.

| Variable | Purpose |
| --- | --- |
| `YAAF_ACCOUNT_URL` | The page's address. HTTPS, except on localhost. |
| `YAAF_ACCOUNT_SECRET` | At least 32 characters, shared with the page. |
| `YAAF_ACCOUNT_LABEL` | What Studio calls the page. `Account` by default. |

Studio sends the page a `POST` with one form field, `token`: a JWT signed with the secret (HS256), valid for 2 minutes. Its claims are `aud` (`yaaf-account`), `org`, `orgName`, `email`, `name`, `iat`, `exp` and `jti`. Check the signature, `aud` and `exp`, and accept each `jti` once.

To send people to the page from somewhere else, link to `/account` in Studio. They sign in first if they need to. Studio passes on `?next=`, a word of up to 40 lowercase letters, digits and hyphens, as a second form field, so the page can open the right part of itself.

You can put a short note next to the page's name in the sidebar with an admin or `metering` API key. With `until`, Studio adds the days that are left. An empty `status` removes the note.

```bash
curl -X PUT "https://yaaf.example.com/v1/organizations/$ORG_ID/account" \
  -H "X-Yaaf-API-Key: $YAAF_API_KEY" -H "Content-Type: application/json" \
  -d '{"status": "Active", "until": "2027-06-30T00:00:00Z"}'
```

When a request is refused because of one of the organization's limits, the error has `"code": "organization_limit"`, and Studio shows the admins a link to the page.

## Connect AI apps (MCP)

The control plane serves an MCP server at `/mcp`, so people can [set up yaaf and build agents from an AI app](../docs-site/guides/ai-apps.md). It also runs the OAuth sign-in those apps use. For apps to sign in:

- Set `YAAF_PUBLIC_URL` to the https address people use. Without it, sign-in works only when the app and yaaf are on the same machine.
- Turn on single sign-on. People sign in to Studio to allow an app, and an API key can't do that for them.
- Send `/mcp`, `/oauth/` and `/.well-known/` to the control plane if a proxy in front of it routes by path.
- Set `YAAF_JWT_SECRET` to the same value on every instance. It signs the request that the consent page shows.

The control plane downloads each app's client metadata document from the https address the app names. It refuses private addresses and redirects. If outbound traffic is restricted, allow the hosts of the apps you want to support.

With authentication off, `/mcp` needs no sign-in and acts as the local admin, like the rest of the API.

## Storage

| Without Postgres | With Postgres (`YAAF_DATABASE_URL`) |
| --- | --- |
| Agents, threads and settings in files under `-data-dir` (`/data` in the image). Vault secrets in `<data-dir>/control-plane/vault.json`, encrypted, mode 0600. One replica only. | Everything in Postgres, migrated on start. With Redis as well, you can [run several instances](#several-instances). |

Workspace files for agents with the file tool can be snapshotted to S3 or MinIO (`YAAF_S3_ENDPOINT`, `YAAF_S3_BUCKET`). With Postgres and Redis but no bucket, they are kept in Postgres, up to 100 MB compressed for each thread. A thread's snapshot holds its workspace files plus, for each harness, its native session state and the per-thread home directory the worker ran with (for Claude Code, its config directory with session transcripts), so treat the bucket or database as holding conversation content. Only regular files and directories are archived: symlinks in the workspace are skipped (and logged), never followed.

### Several instances

Several control-plane instances can serve the same install, so one can stop, fail or be upgraded while the others keep answering. They need:

- the same `YAAF_DATABASE_URL`, `YAAF_REDIS_ADDR`, `YAAF_VAULT_SECRET` and `YAAF_JWT_SECRET`
- a Redis that only the control plane can reach. yaaf's client doesn't sign in or use TLS, and whoever can write to that Redis can approve agents' tool calls.
- CPU that is always allocated. On Cloud Run choose instance-based billing, because turns go on after the request that started them. If you run one instance, you can [use request-based billing](#cloud-run-with-request-based-billing) instead.

A turn runs on the instance that started it. Everything else works through any instance: approvals, sign-ins, live events, a thread's files, Slack and Teams messages, and the calls of agents on [Vertex AI](vertex-ai.md) or on [clusters that joined with a token](#the-agent-plane-chart). Settings changed on one instance reach the others within a few seconds.

**When an instance stops,** it takes no new runs (503 with `Retry-After`) and lets its turns finish for `YAAF_SHUTDOWN_GRACE_SECONDS`: 20 by default, and 4 on Cloud Run, which allows 10 seconds in total. Turns that are still running then are recorded as failed, and the error asks the user to send the message again. [Long-running runs](#runtime-drivers) are handed over instead. Elsewhere, let the platform wait at least 10 seconds longer than that before it kills the process. With the `docker` and Kubernetes drivers, make it 60 seconds longer: the sandboxes then have time to save their threads' files. The Helm chart does.

**When an instance dies,** another one records its turns as failed after `YAAF_INSTANCE_TIMEOUT_SECONDS` (60) without a sign of life. An install without Postgres does this when it starts again.

**A connected agent plane** keeps one connection open, to any instance, and the others reach it through that one. When its instance stops, it connects to another within seconds. Turns that other instances started on it go on, and new turns wait up to 15 seconds for it to come back. Upgrade agent planes to this release too: older ones work, but they don't repeat a request that was lost with an instance, so a turn that was asking for an approval at that moment fails.

### Cloud Run with request-based billing

With request-based billing, Cloud Run gives the server CPU only while it answers a request. If the minimum number of instances is 0, it also stops an idle server. Schedules then fire late, and turns nobody watches, such as those from Slack or a schedule, can stall. If you run one instance, you can fix both with a [Cloud Tasks](https://cloud.google.com/tasks) queue:

- yaaf books a wake-up for the moment the next schedule is due. Nothing runs in between, so the server and a serverless Postgres can still go idle.
- While a turn, job, Slack or Teams answer, or webhook delivery is running, yaaf keeps one request to its own public address open. You pay for the CPU during that time, including while a turn waits for an approval.

Create the queue before you deploy:

```bash
gcloud services enable cloudtasks.googleapis.com --project my-project
gcloud tasks queues create yaaf-wake --project my-project --location us-east1
gcloud tasks queues add-iam-policy-binding yaaf-wake --project my-project --location us-east1 \
  --member serviceAccount:yaaf-controlplane@my-project.iam.gserviceaccount.com \
  --role roles/cloudtasks.enqueuer
```

Then start the control plane with `YAAF_WAKE_QUEUE=projects/my-project/locations/us-east1/queues/yaaf-wake`. You also need `YAAF_PUBLIC_URL`, `YAAF_JWT_SECRET`, Postgres, a maximum of one instance and a request timeout of 60 minutes.

If you change `YAAF_JWT_SECRET` later, purge the queue, because calls that are already booked carry the old token.

Slack's Socket Mode and connected agent planes need a connection that is always open, so use instance-based billing with them.

## Runtime drivers

`-driver` (or `YAAF_DRIVER`) picks where workers run:

- `process` (default): a child process per turn, next to the control plane, as the same user. There is no sandbox: the control plane hides its memory and environment from workers, file tools are confined to each run's workspace, and `Bash` is off unless you set `YAAF_ALLOW_PROCESS_BASH=1`. Use `docker` or `gke-gvisor` for agents you don't trust with that.
- `docker`: a container per turn, from `node:22-slim` for the Claude, OpenAI and Pi harnesses, `yaaf-worker-antigravity` for `antigravity-sdk` and `python:3.12-slim` for `google-adk`. The shell of the harnesses other than Claude's is in `yaaf-sandbox`, which `make build` puts into `bin/`. Without it, yaaf takes the one of the `yaaf-worker-python` image. The proxies bind the `docker0` bridge so containers can reach them.
- `gke-gvisor`: a gVisor-sandboxed pod per turn. Set `YAAF_PROXY_ADVERTISE_HOST` to the agent plane pod's IP so sandboxes can reach its proxies. Set `YAAF_SANDBOX_WARM_POOL_SIZE=<N>` (for example `2`) to keep that many idle gVisor pods booted per harness. yaaf claims them with `kubectl exec`, for sub-second cold starts, and recycles each pod right after its turn, so tenant state is never reused.
- `kubernetes`: the same sandbox pods as `gke-gvisor`, for clusters without gVisor. They use the cluster's default runtime unless you set `YAAF_SANDBOX_RUNTIME_CLASS`.
- `vertex-agent-engine`: Google's managed agent runtime. See [Vertex AI Agent Engine](#vertex-ai-agent-engine-vertex-agent-engine).
- `bedrock-agentcore`, `azure-foundry`: the AWS and Azure equivalents.

A thread keeps its files and its Claude session from one turn to the next on `process`, `docker`, `gke-gvisor` and `kubernetes`, also after a turn that failed, ran out of time or was stopped.

On Kubernetes, each pod copies them from the agent plane when it starts, through the MCP proxy's port, and sends back what changed when the turn ends. What to know:

- A thread can keep 2 GiB, or 100 MB compressed if the control plane stores the files in Postgres. The run shows a warning when files couldn't be saved. The copying counts towards `sandboxTimeoutSec`. A turn that is stopped has 30 seconds to save.
- The Claude session is in `/tmp`, which holds 512 MiB. Everything else in `/tmp`, and programs installed outside `/workspace`, are gone after the turn. Symbolic links aren't copied, except those in the folders of [Git repositories](#git-repositories).
- During a turn, Claude's shell and built-in file tools work on the pod's copy, and yaaf's own file tools (`workspace_read_file` and the like) on the agent plane's. For the other harnesses, yaaf's file tools work on the pod's copy too if the agent has the shell. If both change a file, the newer version keeps the name and the other is saved next to it, as `notes.older.txt`.
- The sandbox images must have the agent plane's version. With older ones turns run, but nothing is kept and the agent plane logs a warning. If you build your own, start from `deploy/Dockerfile.worker` and keep its entrypoint, `/yaaf/bin/yaaf-sandbox`.

**Long-running agents.** An agent with `runtime.longRunning: true` can work for hours on `process`, `docker`, `gke-gvisor` and `kubernetes`, on every harness except `antigravity-sdk` and `demo`. If its container or pod is lost, the run goes on in a new one with the files and the conversation that were saved last. It fails when three sandboxes in a row stop before the agent got any further, when no new one starts for 10 minutes, or when it has lost 50. `sandboxTimeoutSec` counts only the time the agent works, and not the time it waits for a person or for your app. Settings on the agent plane:

- `YAAF_MAX_WORKING_TIME` (default `8h`): the most any run may work, whatever its agent says. The clock stands still while a tool call waits for a person or the app and the agent makes no model calls. A run ends 7 days after it started in any case.
- `YAAF_CHECKPOINT_INTERVAL` (default `1m`): on Kubernetes, how often a pod sends its changed files to the agent plane while the agent works. What the agent did after the last time is lost with the pod. On `process` and `docker` the files are on the agent plane's disk already.

With a shared store (S3 or Postgres), the agent plane also copies a working thread's changed files there, at half that rate: every 2 minutes by default. Long-running runs don't use the warm pool. On `google-adk` they always use yaaf's own loop, and never the `google-adk` package. A schedule or background job counts as done once it has started a long-running run. When another agent delegates to a long-running agent, that run has at most 30 minutes.

A long-running run also goes on when the control plane stops, is upgraded or crashes. With Postgres and Redis another instance takes it over: at once if its instance shut down, and after `YAAF_INSTANCE_TIMEOUT_SECONDS` if it died. Otherwise the run goes on when the server starts again.

- **On a connected cluster** the agent keeps working meanwhile and reports what it did once it can. The agent plane tries for up to 24 hours. If the agent plane itself is restarted, the run goes on when it is back, so give it a persistent volume or a shared store. A run fails when its cluster has been away for 15 minutes.
- **On the built-in cluster** the agent works inside the server's own agent plane, so it goes on in a new sandbox. If the machine and its disk are gone, it starts from the last copy in the shared store.

The thread's next message waits until the run has ended, also while no server has it.

When the conversation of a long-running run gets longer than about 120,000 tokens, the model writes a summary that takes its place, together with the user's own messages. Claude Code decides this by itself, and for the other harnesses yaaf does it. It also does so when the model answers that the conversation is too long.

The connected cluster needs an agent plane of this version. Long-running runs on older ones fail with a message that says so.

`POST /v1/runs/{runId}/messages` sends the agent a message while it works, and `POST /v1/runs/{runId}/cancel` stops it. A long-running run is checked against the workspace's and the customer's budget every minute, together with the others on its server instance, and ends when the budget is used up. On an install where customers sign up themselves, their agents can only be long-running on clusters they connected.

The LLM and MCP proxies bind ports chosen at startup, except under `gke-gvisor` and `kubernetes`, where they bind 8091 (LLM) and 8092 (MCP) so the sandbox `NetworkPolicy` can admit only those. Set `YAAF_LLM_PROXY_PORT` and `YAAF_MCP_PROXY_PORT` to pin other ports with any driver, and keep the `NetworkPolicy` in step.

Agents may only reach public addresses through their own settings: a custom `runtime.providerBaseUrl` or an MCP server the agent defines itself (not one from the workspace catalog) may not point at loopback, private, link-local (cloud metadata) or other internal addresses, or at an address of the machine yaaf runs on, and redirects are never followed. For local development against simulators, `YAAF_ALLOW_PRIVATE_PROVIDER_URLS=1` and `YAAF_ALLOW_PRIVATE_MCP_URLS=1` lift this; never set them where agent specs are not fully trusted. Endpoints the operator configures (provider settings, catalog MCP servers) are not restricted.

### Sandbox environments

Admins of a workspace can give agents [an image, packages, a size and a list of hosts](../docs-site/guides/sandbox-environments.md) with `docker`, `gke-gvisor` and `kubernetes`. The other drivers refuse those agents. On an install where customers sign up themselves, their agents can only use an environment on clusters they connected.

The sandboxes of these agents have no network of their own. Everything goes through the agent plane's MCP proxy port, which allows the environment's hosts and refuses private addresses. What to know:

- On Kubernetes this needs a network plugin that enforces `NetworkPolicy`, and the policy from this version of the Helm chart. The sandbox checks that it can't reach the internet, or another port of the agent plane, directly. If it can, the run fails.
- The agent plane pulls images from the registries that its Docker host or Kubernetes nodes can use.
- The result of an environment's setup is kept in the agent plane's data directory, under `environments`, for 14 days after its last use. Without a persistent volume, the setup runs again after a restart.
- These agents don't use the warm pool.
- On Kubernetes, their pods request 10 GB of `ephemeral-storage`, or the environment's `diskGb`. Your nodes need that much free disk for each run at the same time.
- A setup can take 30 minutes. It goes on when the run that needed it is stopped, and the next run gets the result.

Settings on the agent plane:

- `YAAF_SANDBOX_MAX_CPU` (default `8`), `YAAF_SANDBOX_MAX_MEMORY_MB` (default `16384`) and `YAAF_SANDBOX_MAX_DISK_GB` (default `50`): the most that an environment can ask for. A run that asks for more fails.
- `YAAF_ALLOW_PRIVATE_EGRESS=1`: lets environments name hosts with private addresses, for example a server in your own network. An environment with an open network still has to name them. Set it only where you trust the workspace's admins with that network. Cloud metadata and the agent plane's own machine stay refused.

### Thread volumes on Kubernetes

On Kubernetes, each turn runs in a new pod. By default the thread's files are copied to the pod before the turn and back to the agent plane after it, which limits them to what can be copied each time. With thread volumes, `/workspace` is on a `PersistentVolumeClaim` of the thread's own. A large repository, a dataset or a `node_modules` folder is then still there in the next turn.

Turn them on in either Helm chart:

```yaml
sandbox:
  threadVolumes:
    size: 20Gi
    storageClassName: "" # the cluster's default
    keepDays: 30
```

Without the charts, set `YAAF_THREAD_VOLUME_SIZE`, `YAAF_THREAD_VOLUME_CLASS` and `YAAF_THREAD_VOLUME_DAYS` on the agent plane. Its service account needs to create, get, list, patch and delete `persistentvolumeclaims` in the sandbox namespace.

- The agent plane still gets a copy of the files, for yaaf's file tools and in case the volume is lost. Only changes are copied. `node_modules`, `.venv`, `venv` and `__pycache__` folders, and files over 256 MB, stay on the volume. When a file grows past that size, its older copy is removed.
- A sandbox environment's `diskGb` sets the size of a new volume. Volumes that exist keep their size.
- A volume is deleted with its thread, or when the thread had no turn for `keepDays` days, which must be 8 or more. The copy stays, and a later turn gets a new volume with it. A cluster you connected with `yaaf cluster` doesn't hear about deleted threads, so its volumes go after `keepDays` days.
- If a volume is full, the thread's turns still run, so the agent can delete something. The turn shows a warning, and new uploads reach the volume once there is room.
- Turning thread volumes off leaves the existing volumes in the cluster. Delete them with `kubectl delete pvc -n <sandbox namespace> -l app.kubernetes.io/component=thread-volume`. What was only on a volume is then gone.
- yaaf looks for idle volumes at most once an hour, when it creates a new one.
- The warm pool is off, because a pod gets its volume when it starts.
- You pay your cloud provider for the full size of each volume, so choose `size` and `keepDays` with the number of threads in mind.

### Git repositories

Admins of a workspace can give agents [Git repositories](../docs-site/guides/git-repositories.md) with `docker`, `gke-gvisor` and `kubernetes`. The other drivers refuse those agents. On an install where customers sign up themselves, their agents can only use repositories on clusters they connected.

- The agent plane has to reach the Git host over HTTPS. For a host with a private address, or one without TLS, set `YAAF_ALLOW_PRIVATE_EGRESS=1` on the agent plane.
- The control plane reaches GitHub's API to make tokens for a GitHub App, and the Git host when an admin tests an entry or a knowledge source reads a repository. The second needs the `git` command, which is in yaaf's image. For a host with a private address it needs `YAAF_ALLOW_PRIVATE_PROBES=1`, which lifts the same check for its other connection tests.
- For [pull requests](../docs-site/guides/git-repositories.md#pull-requests), the agent plane calls GitHub's tool server at `api.githubcopilot.com`, or at `copilot-api.<your subdomain>.ghe.com`. GitHub doesn't run one for a GitHub Enterprise Server. Run [your own](https://github.com/github/github-mcp-server) there with its `http` command, and set `YAAF_GITHUB_MCP_URL` on the agent plane to the host and its server's address, such as `github.acme.com=https://github-mcp.acme.com`. Separate several with commas. With each call, a server gets the workspace's Git credential for its host.
- With `docker`, runs with repositories use an image with Git, unless their sandbox environment names another: `node:22`, `python:3.12` for `google-adk`, and yaaf's own for `antigravity-sdk`.
- With `docker` they also need `yaaf-sandbox`, which clones the repositories. `make build` puts it in `bin/`. Without it, the agent plane takes it from the release's `yaaf-worker-python` image.

### Google harnesses

`antigravity-sdk` is the default harness for Gemini, and runs Google's Antigravity SDK. The all-in-one, agent plane and sandbox images include it.

- **From source:** `make build` installs the SDK in `workers/worker-antigravity/.venv`, which needs Python 3.10 or later. If that failed or you skipped it, run `make antigravity`. Without the SDK, runs fail with that instruction.
- **`docker` driver:** containers for this harness use `ghcr.io/kimayatech/yaaf-worker-antigravity`. Set `YAAF_SANDBOX_IMAGE_ANTIGRAVITY` to use another image, such as one from your own registry.
- **Tools:** agents get the tools you give them in yaaf, so tool rules and approvals apply. The SDK's own file, web and subagent tools are off. So is its shell: an agent with `bash` gets yaaf's.
- **Other endpoints:** the SDK calls Gemini's native API. If the Google provider's URL only offers the OpenAI-compatible API, such as a gateway or a local server, the harness uses yaaf's own agent loop instead. yaaf takes a URL ending in `/v1beta/openai` to serve both. Set `YAAF_AGY_MODE` to `sdk` or `compat` on the agent plane to choose yourself.

`google-adk` always runs yaaf's own agent loop against Gemini's OpenAI-compatible API. Google's ADK library can't run behind yaaf's model proxy, which every run goes through.

### Antigravity SDK (`antigravity-sdk`) authentication

The `antigravity-sdk` worker (`workers/worker-antigravity/worker.py`) supports all three non-interactive ways to authenticate with Google:

1. **Gemini Developer API key (default):** Add the Gemini key in **Integrations → Model providers**, or set `GEMINI_API_KEY`. The worker calls `/llm/gemini` on yaaf's LLM proxy, which adds the key, so the worker never gets it.
2. **Vertex AI Express Mode API key:** Set `VERTEX_API_KEY` on the agent plane and `harnessOverrides["antigravity-sdk"] = {"vertex": true}` on the agent. The key goes only to workers of agents that ask for Vertex, never in `AgentSpec`.
3. **Vertex AI with Google Cloud credentials (service account, ADC, Workload Identity):** Set `YAAF_ALLOW_VERTEX_ADC=1` on the agent plane and `harnessOverrides["antigravity-sdk"] = {"vertex": true, "project": "<gcp-project>"}` on the agent. The agent needs no Gemini key, but the Google provider must be enabled. The identity needs `roles/aiplatform.user` on that project, with the Vertex AI API on.

For the third, the `process` driver finds credentials in the usual order: `GOOGLE_APPLICATION_CREDENTIALS`, your `gcloud auth application-default login`, then the metadata server on Google Cloud. The `docker` driver mounts the first two into the container. On GKE, attach Workload Identity to the sandbox ServiceAccount.

yaaf calls models on the `global` location unless the agent sets `"location"`. Google serves the current Gemini models there, and answers 404 for them in most single regions, `us-central1` included.

### Vertex AI Agent Engine (`vertex-agent-engine`)

Turns run in Google's managed runtime. Add it in Studio next to the built-in cluster, or use it for every agent with `YAAF_DRIVER=vertex-agent-engine`. [Vertex AI](vertex-ai.md) has the whole setup.

## BYOC clusters

1. In Studio, **Fleet → Deploy cluster** creates the cluster and shows a scoped join token **once**.
2. On the target network: `export YAAF_CLUSTER_TOKEN=<token>` and run one of the install commands Studio shows: Helm for a Kubernetes cluster, Docker for a single host, or the `yaaf-dataplane` binary. For a Kubernetes cluster, operators can also give Studio a kubeconfig, and the control plane runs Helm for them.
3. Give the agent plane its model provider keys. It doesn't receive the control plane's: turns use the keys in its own environment. It reports which providers have a key (names only, never the keys), and Studio shows that on the cluster's page.
4. Point an agent at it with `runtime.clusterId`. To start every agent created in Studio there, make it the default cluster under **Settings** or in the *Get started* card. Existing agents, and agents created with the API or CLI, keep the cluster in their own spec.

The control plane URL has to be reachable from the target network. Studio uses the address you opened it at, so `localhost` only works for an agent plane on the same machine.

From a terminal, [`yaaf cluster create`](../docs-site/guides/cli.md#clusters) does steps 1 and 2 for Kubernetes and Docker.

Keep agent planes on the control plane's version. Studio and `yaaf cluster status` show the version each one runs, and `yaaf cluster upgrade` moves a Helm install to the right one.

### The agent plane chart

`deploy/helm/yaaf-dataplane` is published with each release as `oci://ghcr.io/kimayatech/charts/yaaf-dataplane`. It installs one agent plane, and no control plane. Each release is named after its cluster ID, so several can share a namespace. With the `gke-gvisor` driver (or `kubernetes`, for clusters without gVisor) it also creates a sandbox namespace, `yaaf-sandboxes-<cluster id>`, where the agent plane may manage pods, and a `NetworkPolicy` that limits sandbox pods to DNS, this agent plane's two proxies and public HTTPS. A second `NetworkPolicy` limits the pods of agents with a [sandbox environment](#sandbox-environments) to the two proxies.

Provider keys come from an optional Secret in the release namespace, `yaaf-provider-keys` by default (`providerKeysSecret`):

```bash
kubectl -n yaaf create secret generic yaaf-provider-keys \
  --from-literal=ANTHROPIC_API_KEY="$ANTHROPIC_API_KEY"
kubectl -n yaaf rollout restart deployment yaaf-dataplane-<cluster id>
```

Workspaces live in the pod and are lost when it is replaced. Set `dataVolume` to a PersistentVolumeClaim to keep them. See [`values.yaml`](../deploy/helm/yaaf-dataplane/values.yaml) for the rest.

In the Docker install, the container is the boundary around the whole agent plane and turns run in it as processes. For a container per turn, run the binary on a host with Docker and `-driver docker`.

Each scoped token acts only for its own cluster's runs, end users and memory. Token hashes are kept in the vault, so clusters reconnect after a control-plane restart. A shared `YAAF_CLUSTER_TOKEN` on the control plane accepts any cluster and is meant for single-cluster setups.

## Kubernetes

`deploy/helm/yaaf` installs the control plane. For a cluster that joins an existing one, use [the agent plane chart](#the-agent-plane-chart). The control plane chart comes with its `yaaf-controlplane` ServiceAccount, a CPU-based HorizontalPodAutoscaler and an egress-isolation `NetworkPolicy` for the gVisor sandbox namespace. Create the `yaaf-system` and sandbox namespaces first.

It reads the database URL, Redis address and vault secret from the `yaaf-secrets` secret (`database-url`, `redis-addr`, `vault-secret`) and enforces authentication by default (`controlPlane.enforceAuth`). When auth is enforced or more than one replica can run, the secret also needs `jwt-secret`, a long random value every replica uses to sign and verify end-user tokens.

The chart pins the agent plane's LLM and MCP proxies to fixed ports (`sandbox.proxyPorts`, 8091 and 8092 by default, passed to the control plane as `YAAF_LLM_PROXY_PORT` and `YAAF_MCP_PROXY_PORT`), and sandbox pods may reach the control-plane and data-plane pods on those ports only; `sandbox.proxyEgress.ports` admits extra ones.

Set `controlPlane.driver: gke-gvisor` to run turns in sandbox pods. Per-harness sandbox images (`yaaf-worker-claude`, `yaaf-worker-openai`, `yaaf-worker-pi`, `yaaf-worker-python`, `yaaf-worker-antigravity`) are published to GHCR by the release workflow (`deploy/Dockerfile.worker`).

When the control plane serves Studio (`-studio-dir` or `YAAF_STUDIO_DIR`), it also serves the floating chat widget at `/yaaf-widget.js`.

## Observability

Set the standard OpenTelemetry variables and the control plane sends one trace per run over OTLP/HTTP (JSON) to any collector or vendor that accepts it:

```bash
OTEL_EXPORTER_OTLP_ENDPOINT=https://otel-collector.example.com:4318
OTEL_EXPORTER_OTLP_HEADERS="Authorization=Bearer%20<token>"   # optional, URL-encoded
OTEL_SERVICE_NAME=yaaf-controlplane                           # optional
```

`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` overrides the full URL. Only the `http/json` protocol is supported; gRPC and protobuf aren't.

This sends the traces of every workspace to one place. [Send traces to OpenTelemetry](../docs-site/guides/traces.md#what-a-trace-contains) lists the spans and attributes. Set `YAAF_OTEL_REDACT=1` to leave end-user ids, account ids and error text out of all exported traces.

Workspace admins can also send their own workspace's traces to [an endpoint they choose](../docs-site/guides/traces.md), under **Developers → Trace export** in Studio. The two work independently, so a run's trace goes to both if both are set. Workspace endpoints must be public `https` addresses. `YAAF_ALLOW_PRIVATE_WEBHOOKS=1` allows private addresses and plain `http`, for webhooks as well, so leave it off if people you don't trust can be workspace admins.

## Terms and privacy links

To link your own terms and privacy policy under Studio's sign-in form, set either or both of these on the control plane:

```bash
YAAF_TERMS_URL=https://example.com/terms
YAAF_PRIVACY_URL=https://example.com/privacy
```

## Studio analytics

Studio sends no usage data by default. To send it to your own [PostHog](https://posthog.com) project, set both of these on the control plane:

```bash
YAAF_STUDIO_POSTHOG_KEY=phc_...                    # the project token
YAAF_STUDIO_POSTHOG_HOST=https://us.i.posthog.com  # or your region's API host
```

Studio then reports page views, clicks and page speed, and stores a PostHog cookie in the browser. IDs and search parameters are removed from page addresses, and the text and attributes of what people click are left out. Sessions aren't recorded. People who sign in with SSO are told apart by a SHA-256 hash of their email address.

## Spend controls

- **Monthly budget:** `PUT /v1/workspace` with `{"monthlyBudgetUsd": 500}` stops new runs once the month's estimated model spend (UTC calendar month) reaches it. API calls get a 402 and Slack/Teams users get a message. A budget on the operator workspace applies to each tenant separately (it is not a shared pool); set one tenant's own budget with `X-Yaaf-Workspace: <tenant>`. Sending `0` removes a budget, and a tenant without its own falls back to the operator's. Failed runs count too. A model yaaf has no price for yet is [estimated from similar models](#new-models).
- **Per-user limits:** `{"endUserLimits": {"runsPerMinute": 10, "runsPerDay": 200}}` caps each end user (429 with `Retry-After`).
- **Per-account limits:** if your customers are companies, `{"accountLimits": {"runsPerDay": 1000, "monthlyBudgetUsd": 100}}` caps each [customer account](../docs-site/guides/customer-accounts.md#limits). An account can have its own limits.

With `YAAF_REDIS_ADDR` set, per-user and per-account limits are enforced atomically across all control-plane replicas. Without Redis, each replica counts on its own, in memory. Spend is estimated from list prices, so use budgets as a guard rail and not for billing.

## New models

Agents can use any model id the provider accepts, and Studio lists the models your key can use, so most new models need nothing from you. Two things can lag behind.

**Prices.** yaaf has the list prices of current models, with cached tokens at their own price. It leaves out surcharges for very long prompts. Until a new model has a price, its cost is estimated from similar models. To get new prices without upgrading, have the control plane follow the catalog in yaaf's repository, which it then reads every hour:

```bash
YAAF_MODEL_CATALOG=https://raw.githubusercontent.com/kimayatech/yaaf/main/control-plane/models/catalog.json
```

This is off by default. The value can also be a file of your own, for example with the prices you negotiated. What you leave out stays built in:

```json
{
  "prices": {
    "claude-opus-5-6": { "input": 3.2, "cacheRead": 0.16, "cacheWrite": 4, "output": 16 }
  }
}
```

Prices are in US dollars per million tokens. `models` sets the suggested models of a harness, such as `"claude-agent-sdk": ["claude-opus-5-6"]`. A price applies to runs that finish after yaaf reads it, and the cost of earlier runs stays the same.

**SDKs.** Now and then a model needs a newer version of its maker's SDK. In a clone of yaaf at the version you run, update the SDK and build:

```bash
node scripts/harness-sdks.mjs update claude   # or openai, pi, antigravity
npm ci && make build
```

If you run containers, build the image from that clone instead, such as `docker build -f deploy/Dockerfile.controlplane -t yaaf-controlplane:new-sdk .` With the `docker`, `gke-gvisor` or `kubernetes` driver, build the worker image (`docker build -f deploy/Dockerfile.worker --build-arg HARNESS=claude .`) and name it in `YAAF_SANDBOX_IMAGE_CLAUDE`. On Vertex AI, update the engine too.

## Upgrading

- Container tags follow releases (`0.3.0`, `0.3`, `latest`). Prereleases such as `0.2.0-alpha.5` get only their full version, never `latest`. Pin a version in production.
- Postgres migrations run on start. One of this release replaces an index on `canonical_events`, and new events wait until it is built. If that table has millions of rows, upgrade at a quiet time.
- Read the release notes for spec changes. For example, MCP server names containing `__` or `:`, or starting with `workspace_` or `memory_`, are now rejected and must be renamed on the agent's next edit.

### Upgrading the Helm chart

Check these before running `helm upgrade` on an existing install:

- **Auth stays enforced by default.** `controlPlane.enforceAuth` defaults to `true`, the same as the old chart's fixed `YAAF_ENFORCE_AUTH=1`. Set it to `false` only for a private, single-user install.
- **`jwt-secret` is now required in `yaaf-secrets`** whenever auth is enforced or more than one control-plane replica can run (`replicas > 1`, or autoscaling with `maxReplicas > 1`), which covers the default values. Every replica signs and checks end-user tokens with it. Add it before upgrading, or the new pods won't start (`CreateContainerConfigError`):

  ```bash
  kubectl -n yaaf-system patch secret yaaf-secrets --type merge \
    -p "{\"stringData\":{\"jwt-secret\":\"$(openssl rand -hex 32)\"}}"
  ```

  To use another key in the same Secret, set `controlPlane.jwtSecretKey`. End-user tokens issued before the upgrade were signed with a per-process random key and stop verifying, so clients must fetch new ones.
- **The chart now creates the `yaaf-controlplane` ServiceAccount.** Older charts referenced it without creating it, so you may have made it yourself. Helm won't take over an object it didn't create, so pick one:
  - Keep managing it yourself: set `controlPlane.serviceAccount.create=false` (keep `name: yaaf-controlplane`, or set `name` to your account's name).
  - Let the chart manage it: label and annotate the existing account for your release, then upgrade:

    ```bash
    kubectl -n yaaf-system label serviceaccount yaaf-controlplane app.kubernetes.io/managed-by=Helm
    kubectl -n yaaf-system annotate serviceaccount yaaf-controlplane \
      meta.helm.sh/release-name=<release> meta.helm.sh/release-namespace=<release-namespace>
    ```
  - Use a different name: set `controlPlane.serviceAccount.name` (with `create=true` the chart creates it). Any RoleBinding you made for the old name has to be changed too. The chart's own bindings use the configured name.

  The chart's account only mounts an API token when `controlPlane.driver` is `gke-gvisor`.
- **Upgrade all control-plane replicas together when moving to per-cluster BYOC join tokens.** Older releases kept every cluster's join-token hash in one `__fleet:token-hashes` vault entry. The first new replica to start copies it to one entry per cluster, records that it did, and removes the old entry. It never reads that entry again, so a token deleted or rotated afterwards can't come back. An old replica still running during a rolling upgrade keeps reading and writing the old entry. Clusters deployed or rotated there won't be seen by new replicas, and deletes made on new replicas don't reach old ones. Upgrade replicas together, for example with `kubectl -n yaaf-system scale deployment yaaf-controlplane --replicas=0` before `helm upgrade`, or with a `Recreate` rollout. Avoid deploying, rotating or deleting BYOC clusters while the rollout is in progress. Re-rotate any cluster token changed during a mixed-version window.
