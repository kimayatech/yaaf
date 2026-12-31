# Command line

The `yaaf` command runs yaaf locally and manages agents on any control plane. Download it from the [releases page](https://github.com/kimayatech/yaaf/releases), or build it from a checkout with `make build`.

## Connect to a control plane

```bash
yaaf login                            # yaaf Cloud
yaaf login https://yaaf.example.com   # your own control plane
```

It asks for an API key, which an admin creates in Studio under **Developers → API keys**, checks it and saves it in your user configuration folder. `yaaf logout` removes it. Without a login, the CLI talks to `http://127.0.0.1:8080`.

In CI, set variables instead. They win over a saved login:

| Variable | Purpose |
| --- | --- |
| `YAAF_URL` | The control plane to talk to |
| `YAAF_API_KEY` | An API key. A saved key is only sent to the control plane it was saved for. |

## Local commands

| Command | What it does |
| --- | --- |
| `yaaf dev` | Starts a control plane and Studio on your machine. Needs a [source checkout](../../docs/getting-started.md) for the workers. |
| `yaaf init [name]` | Writes a starter `agent.json`. |
| `yaaf validate <file>` | Checks an agent file against the spec. |
| `yaaf version` | Prints the version. |

`yaaf init` takes `-harness` (`demo` by default), `-model`, `-o` for the file name, and `-force` to overwrite.

## Agents

### yaaf push

```bash
yaaf push agent.json
```

Creates the agent, or publishes a new version of it to `dev`.

### yaaf promote

```bash
yaaf promote agt_... -note "Shorter answers"
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `-version` | The version in `dev` | Version to promote. Use an older one to roll back. |
| `-env` | `prod` | Environment to move: `dev` or `prod` |
| `-note` | none | Release note, shown in Studio |

### yaaf agents

Lists agents and the version in each environment.

### yaaf chat

```bash
yaaf chat agt_... "Where is my order?"
```

Streams the reply. Leave out the message for an interactive chat.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-env` | The latest version | Run `dev` or `prod` instead |
| `-thread` | A new thread | Continue this thread |

### yaaf logs

```bash
yaaf logs agt_... -status failed
```

Shows recent runs with status, tokens and cost. Leave out the id for all agents. `-n` sets how many (20 by default), and `-status` takes `running`, `completed`, `failed` or `cancelled`.

### yaaf eval

```bash
yaaf eval agt_... cases.json -target env:prod -target env:dev -min-pass 0.9
```

Runs an [eval](evals.md) and exits with an error if a target does badly.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-target` | The latest version | What to test. Repeat it to compare. Join parts with `+`: `env:prod`, `version:3`, `harness:<name>`, `model:<id>`. |
| `-min-pass` | `1.0` | Lowest acceptable pass rate, from 0 to 1 |
| `-name` | none | A name for the eval |
| `-timeout` | `30m` | How long to wait |

### yaaf apply

```bash
yaaf apply ./support-desk -answer company=Acme
```

Creates or updates everything a [bundle](bundles.md) describes: its agents, tool servers and schedules. It takes a folder that holds `bundle.json`, or one JSON file. The command lists what it would change and asks before it changes anything. Agents land in dev; `yaaf promote` publishes them.

| Flag | Meaning |
| --- | --- |
| `-answer key=value` | An answer to one of the bundle's questions. Repeat it for more. |
| `-answers file.json` | A JSON file of answers, by question key |
| `-harness`, `-model` | The harness and model for agents whose spec names neither. Give both. |
| `-dry-run` | Show what would change and stop |
| `-yes` | Apply without asking. Needed when the command doesn't run in a terminal. |

In a terminal, the command asks the questions you didn't answer with a flag. When the workspace has applied the bundle before, the answers from that apply are used again unless you give others.

## Clusters

A [cluster](../../docs/self-hosting.md#byoc-clusters) runs agents in your own cloud. These commands need an admin's API key.

### yaaf cluster create

```bash
yaaf cluster create prod-eu -region eu-west-1 -apply
```

Registers the cluster and installs its agent plane with Helm, in the current `kubectl` context. Without `-apply` it prints the commands for you to run. It then shows how to give the cluster a model key, which stays there.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-target` | `kubernetes` | `kubernetes`, `gke-gvisor` for sandboxed pods, or `docker` for a single host |
| `-region` | The control plane's default | A label, shown in Studio |
| `-namespace` | `yaaf` | Kubernetes namespace to install in |
| `-control-plane-url` | The address in `YAAF_URL` or your login | Where the cluster reaches the control plane. A Kubernetes cluster can't use `127.0.0.1`. |
| `-apply` | off | Run Helm now |
| `-context` | The current one | `kubectl` context to install in, with `-apply` |

### yaaf cluster list and status

```bash
yaaf cluster list
yaaf cluster status cls-... -wait
```

`status` shows whether the cluster is connected, its version and which model providers it has keys for. `-wait` waits up to five minutes for it to connect.

### yaaf cluster upgrade

```bash
yaaf cluster upgrade cls-... -apply
```

Moves a Helm install to the control plane's version and keeps its settings. Without `-apply` it prints the command. It needs Helm 3.14 or later. `-context` picks another `kubectl` context, as in `create`.

### yaaf cluster delete

```bash
yaaf cluster delete cls-...
```

Disconnects the cluster, revokes its token and prints the command that uninstalls it. `-yes` skips the question.
