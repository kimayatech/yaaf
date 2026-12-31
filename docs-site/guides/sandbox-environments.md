# Sandbox environments

A sandbox environment describes the machine an agent works in: its image, the packages on it, its size, and the hosts it can reach. Create one in Studio under **Sandboxes**, then pick it in the agent's **Harness & model** settings. Several agents can share it.

Without one, an agent works in yaaf's own image, with the network access that its cluster gives it.

## What you need

- Any harness except `demo`. Agents on `google-adk` and `antigravity-sdk` can only use an environment [without an image of its own](#image).
- An agent plane on the `docker`, `kubernetes` or `gke-gvisor` [driver](../../docs/self-hosting.md#runtime-drivers). Agents on other drivers fail with a message that says so.
- If your workspace is on someone else's yaaf server, a cluster of your own. Agents with an environment don't run on the shared cluster.
- The admin role, to create or change environments. Developers can use them.

## Create one

This environment has Python with two packages, and can reach one API besides the package registries:

```bash
curl -X POST "$YAAF_URL/v1/sandbox-environments" \
  -H "X-Yaaf-API-Key: $YAAF_API_KEY" -H "Content-Type: application/json" \
  -d '{
    "name": "data-tools",
    "image": "python:3.12-slim",
    "packages": {"pip": ["pandas==2.3.3", "requests==2.32.5"]},
    "setupScript": "mkdir -p /env/data && echo ready > /env/data/status",
    "resources": {"cpu": 2, "memoryMb": 4096},
    "network": {"allowedHosts": ["api.example.com"], "packageRegistries": true}
  }'
```

Name it in the agent's spec, by its name or its id:

```json
{
  "runtime": {
    "harness": "claude-agent-sdk",
    "model": "claude-sonnet-5-5",
    "sandboxEnvironment": "data-tools"
  }
}
```

A run uses the environment as it is when the run starts. You don't need to publish the agent again after you change it.

## Image

Use any Linux image that has a shell and glibc, such as Debian or Ubuntu. Alpine doesn't work. yaaf adds its own worker and Node to the sandbox, so your image doesn't need them. The cluster has to be able to pull the image.

If you leave the image empty, the agent gets yaaf's own, which depends on the agent's harness:

| Harness | yaaf's image has |
| --- | --- |
| `claude-agent-sdk`, `openai-agents-sdk`, `pi` | Node 22 and npm, but no Python |
| `google-adk`, `antigravity-sdk` | Python 3.12 and pip, but no Node |

The last two need yaaf's image, because their workers are Python programs with packages of their own. A run fails if their environment names another.

## Packages and the setup script

`packages.npm` and `packages.pip` are installed first, then the setup script runs. The image has to have npm or Python for them. Put system packages, such as those from apt, in the image.

The setup runs once for each environment and agent plane, before the first run that needs it. If agents with a Node and with a Python image share the environment, it runs once for each. Later runs start with the result. It runs again when you change the image, the packages or the script, when you choose **Set up again** in Studio, or when no run has used the result for 14 days.

- Only what the setup puts in `/env` is kept. The packages go there, `/env/bin` is on the `PATH`, and `HOME` is `/env` while the script runs.
- Runs can read `/env` but not change it. What an agent installs itself is gone after the turn, unless it's in `/workspace`.
- The setup has 30 minutes. Its result can be 2 GiB when compressed.
- If it fails, the run fails with the last lines the setup printed.
- Don't put secrets in the script. Everyone in the workspace can read it, and so can the agents if it writes them to `/env`.

## Network

The sandbox can reach only what the environment allows.

| Setting | What the sandbox can reach |
| --- | --- |
| `allowedHosts` | These hosts. `api.example.com` allows ports 80 and 443, `*.example.com` allows its subdomains, and `db.example.com:5432` allows that port only. |
| `packageRegistries` | The public registries for npm, Yarn, Python, Go, Rust, Ruby and Maven |
| `access: "open"` | Every public host. The other two settings then have no effect. |

Private addresses are refused, unless the operator of the agent plane [allows them](../../docs/self-hosting.md#sandbox-environments) and the list names the host. Cloud metadata services are always refused. The model and the agent's tool servers go through yaaf's own proxies, so they don't need an entry.

The setup has the same access as the agent. To install packages, turn on `packageRegistries`.

Connections go through an HTTP proxy, which is set in `HTTP_PROXY` and `HTTPS_PROXY`. Most tools read those, including git over HTTPS, curl, npm, pip and Node's `fetch`. A program that ignores them, and one that needs its own DNS lookups or UDP, can't connect. When a host is refused, the run's trace has a `policy.blocked` event with its name.

## Size

`resources` takes `cpu`, `memoryMb` and `diskGb`. Leave one out to get the driver's default. `diskGb` applies on Kubernetes. It covers everything the sandbox writes: the workspace, installed packages and temporary files. The default is 10 GB. A cluster can also give each thread [a volume of its own](../../docs/self-hosting.md#thread-volumes-on-kubernetes), and `diskGb` is then the size of that. The operator of the agent plane sets the [largest size](../../docs/self-hosting.md#sandbox-environments) that an environment can ask for.
