# Agent spec reference

An agent is one JSON document. The same spec runs on every harness yaaf supports, so you can switch harness or model without rewriting the agent. The JSON Schema is [`spec/schema.json`](../spec/schema.json); validate a file with `yaaf validate agent.json`.

This page is generated from `spec/schemadoc.go` (`go run ./spec/cmd/specgen`). Do not edit it by hand.

## Example

```json
{
  "apiVersion": "yaaf.dev/v1alpha1",
  "kind": "Agent",
  "metadata": {
    "name": "Support copilot",
    "description": "Answers billing questions"
  },
  "instructions": {
    "system": "You help customers with billing. Be brief."
  },
  "runtime": {
    "harness": "claude-agent-sdk",
    "model": "claude-sonnet-5-5"
  },
  "tools": {
    "mcpServers": [
      {
        "name": "github",
        "url": "https://api.githubcopilot.com/mcp/",
        "auth": {
          "type": "end-user-oauth",
          "provider": "github",
          "scopes": [
            "repo"
          ]
        }
      }
    ],
    "builtIn": {
      "memory": true,
      "workspace": {
        "enabled": false
      }
    }
  },
  "policies": {
    "approvals": {},
    "budgets": {},
    "toolRules": [
      {
        "pattern": "github__delete_*",
        "action": "block"
      },
      {
        "pattern": "github__create_*",
        "action": "approve"
      }
    ],
    "defaultAction": "allow"
  },
  "channels": {
    "web": false,
    "slack": false,
    "teams": false
  }
}
```

## Fields

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `apiVersion` | string |  | Spec version. One of `yaaf.dev/v1alpha1`. Default `yaaf.dev/v1alpha1`. |
| `kind` | string |  | Always `Agent`. One of `Agent`. Default `Agent`. |
| `metadata` | object | yes | Identity of the agent. |
| `metadata.id` | string |  | Agent id. Optional on create: without one the control plane assigns an `agt_` id. Only the operator workspace may choose one (409 if it is already taken); tenant workspaces get a 400 and must omit it. |
| `metadata.name` | string | yes | Display name. |
| `metadata.version` | integer |  | Set by the control plane: each publish creates the next version. |
| `metadata.description` | string |  | Free text shown in Studio. |
| `metadata.labels` | map |  | Key/value labels. `tenantId` is set by the control plane for multi-workspace installs. |
| `instructions` | object |  | What the agent is told. |
| `instructions.system` | string |  | System prompt, given to every harness in its native form. |
| `instructions.skills` | object[] |  | Reusable instruction blocks appended to the system prompt. |
| `instructions.skills.name` | string | yes | Skill name. |
| `instructions.skills.description` | string |  | Short summary, used when `content` is empty. |
| `instructions.skills.content` | string |  | The skill's instructions. |
| `instructions.skills.source` | string |  | Where the skill came from (free text, for your records). |
| `runtime` | object | yes | Which native harness and model run the agent. |
| `runtime.harness` | string | yes | The agent harness. For Gemini, use `antigravity-sdk`, which runs Google's Antigravity SDK with a Gemini API key or Vertex AI; `google-adk` runs Gemini on yaaf's own loop. `demo` needs no model key and replies with scripted text. One of `claude-agent-sdk`, `openai-agents-sdk`, `pi`, `antigravity-sdk`, `google-adk`, `demo`. |
| `runtime.model` | string | yes | Model id for the harness's provider, e.g. `claude-sonnet-5-5`, `gpt-6.2-sol`, `gemini-4-neon`. `GET /v1/models` lists suggestions. |
| `runtime.providerBaseUrl` | string |  | Send this agent's model calls to another OpenAI- or Anthropic-compatible endpoint. If it differs from the workspace's configured URL, calls go out without the workspace key. |
| `runtime.clusterId` | string |  | Run on a connected BYOC cluster instead of the control plane's embedded agent plane. |
| `runtime.longRunning` | boolean |  | For work that takes minutes to hours. The run gets a new sandbox and goes on if its sandbox stops, and `sandboxTimeoutSec` counts only the time it works, not the time it waits for a person. Not on `antigravity-sdk` and `demo`, and only on the `process`, `docker`, `gke-gvisor` and `kubernetes` drivers. Default `false`. |
| `runtime.sandboxEnvironment` | string |  | Id or name of one of the workspace's sandbox environments. It sets the image, packages, size and network of the machine the agent works in. Every harness but `demo`, on the `docker`, `gke-gvisor` and `kubernetes` drivers. One with its own image doesn't work with `google-adk` and `antigravity-sdk`. |
| `runtime.repositories` | object[] |  | Git repositories that yaaf checks out in the agent's workspace, at most 10. Every harness but `demo`, on the `docker`, `gke-gvisor` and `kubernetes` drivers. |
| `runtime.repositories.url` | string | yes | The repository's address, such as `https://github.com/acme/shop`. |
| `runtime.repositories.branch` | string |  | Branch to check out. If unset, the repository's default branch. |
| `runtime.repositories.depth` | integer |  | How many commits of history to fetch. 0 means all. |
| `runtime.repositories.path` | string |  | Folder in the workspace. If unset, the repository's name. |
| `runtime.repositories.push` | string[] |  | Branches that the agent may push, such as `yaaf/*`. If unset, those that the workspace's Git access allows. An empty list means none. Others can't be named here. |
| `runtime.repositories.readOnly` | boolean |  | The agent can't push to the repository, or work with its pull requests unless `pullRequests` is set. Default `false`. |
| `runtime.repositories.pullRequests` | boolean |  | With `readOnly`: the agent can't push, and still gets GitHub's tools for pull requests, if the workspace's Git access allows them. Without `readOnly` the Git access decides, and the control plane sets this in a run. |
| `runtime.fallback` | object |  | A second harness and model to use when the first fails. *Reserved.* |
| `runtime.fallback.harness` | string | yes | Fallback harness. One of `claude-agent-sdk`, `openai-agents-sdk`, `pi`, `antigravity-sdk`, `google-adk`, `demo`. |
| `runtime.fallback.model` | string | yes | Fallback model. |
| `runtime.fallback.providerBaseUrl` | string |  | Fallback endpoint. |
| `runtime.harnessOverrides` | map |  | Per-harness native options, keyed by harness name. Only `antigravity-sdk` reads them today (Vertex AI settings). |
| `tools` | object |  | Tools the agent can call. |
| `tools.mcpServers` | object[] |  | Remote MCP servers. Servers from the workspace catalog use the catalog's URL and credentials. |
| `tools.mcpServers.id` | string |  | Catalog server id, when the server comes from the workspace MCP catalog. |
| `tools.mcpServers.name` | string | yes | Server name, used to prefix its tools (`name__tool`). Must not contain `__` or `:`, or start with `workspace_` or `memory_`. |
| `tools.mcpServers.transport` | string |  | Transport. One of `streamable-http`, `managed-mcp`. Default `streamable-http`. |
| `tools.mcpServers.url` | string | yes | Server URL. |
| `tools.mcpServers.auth` | object |  | How yaaf authenticates to the server. Credentials never reach the sandbox. |
| `tools.mcpServers.auth.type` | string |  | `end-user-oauth` asks each end user to connect their account; `workspace-oauth` uses the account an admin connected for the workspace, and `workspace-secret` a vault secret (both for catalog servers only). One of `none`, `end-user-oauth`, `workspace-oauth`, `workspace-secret`. Default `none`. |
| `tools.mcpServers.auth.provider` | string |  | OAuth provider name, for `end-user-oauth` and `workspace-oauth`. |
| `tools.mcpServers.auth.scopes` | string[] |  | OAuth scopes to request. |
| `tools.mcpServers.auth.secretRef` | string |  | Vault secret name, for `workspace-secret`. Names starting with `__` are reserved. |
| `tools.mcpServers.auth.sendIdentity` | boolean |  | Name the end user, and their customer account if they have one, in the headers of each call. Needs `workspace-secret`. |
| `tools.mcpServers.allowedTools` | string[] |  | Only these of the server's tools are exposed (patterns allowed). |
| `tools.mcpServers.blockedTools` | string[] |  | These of the server's tools are never exposed. |
| `tools.builtIn` | object |  | yaaf's built-in tools. |
| `tools.builtIn.memory` | boolean |  | Long-term memory per end user (`memory_store`, `memory_search`). |
| `tools.builtIn.workspace` | object |  | A file workspace for the run, confined to the thread's workspace directory (`claude-agent-sdk` uses its own file tools; other harnesses get yaaf's workspace tools). |
| `tools.builtIn.workspace.enabled` | boolean |  | Give the agent file tools (read, write, edit, search), confined to the workspace directory. |
| `tools.builtIn.workspace.persistence` | string |  | How long files live. Today the workspace is always kept per thread. One of `none`, `thread`, `user`. *Reserved.* |
| `tools.builtIn.workspace.bash` | boolean |  | Also allow shell commands. Needs a sandboxing driver (`docker`, `gke-gvisor`); on the `process` driver it is off unless `YAAF_ALLOW_PROCESS_BASH=1`. Rules call the tool `workspace:bash`, on `claude-agent-sdk` also `Bash`. |
| `tools.builtIn.delegateAgents` | string[] |  | Ids of the agents in the same workspace that this agent may call with the built-in `delegate_to_agent` MCP tool. It can't call any others. |
| `tools.builtIn.webFetch` | object |  | Reading web pages, with the tool `web_fetch`. yaaf fetches the page and gives the agent its text. |
| `tools.builtIn.webFetch.enabled` | boolean |  | Give the agent the tool. Default `false`. |
| `tools.builtIn.webFetch.allowedHosts` | string[] |  | The hosts it can read from, such as `docs.example.com`, `*.example.com` or `example.com:8443`. Empty means any public host. If the agent has a sandbox environment, that one's network rules apply too. |
| `tools.builtIn.knowledge` | string[] |  | The ids of the [collections of documents](../docs-site/guides/knowledge.md) that the agent can search, with the tools `search_knowledge` and `read_document`. |
| `tools.appActions` | object[] |  | Functions of the app the agent is embedded in, such as opening a record. The agent calls them as `app__name` tools, and the app runs them through [`@yaaf-ai/client`](../clients/js/README.md). They're offered only in turns sent by an app that handles them, so never in Slack, Teams, schedules or evals. Tool rules apply to them as `app:name`. |
| `tools.appActions.name` | string | yes | Action name. Letters, digits, `-` and `_`, starting with a letter; at most 48 characters, without `__`. |
| `tools.appActions.description` | string | yes | What the action does and when to use it, for the model. |
| `tools.appActions.inputSchema` | map |  | JSON Schema of the arguments, with `type` `object`. Without one the action takes no arguments. |
| `tools.appActions.timeoutSec` | integer |  | How long the agent waits for the app's answer, up to 600 seconds. The run's `sandboxTimeoutSec` still applies. Default `60`. |
| `policies` | object |  | Governance for tool calls and spend. |
| `policies.approvals` | object |  | Human-in-the-loop approvals. |
| `policies.approvals.requireApprovalFor` | string[] |  | Tool patterns that pause for approval. Prefer `toolRules` with action `approve`. |
| `policies.approvals.approvers` | string |  | Who may answer the agent's approvals. `anyone` (default): the person talking to the agent, and the workspace's team. `staff`: only the team, in Studio, with an API key or in the Slack approvals channel. One of `anyone`, `staff`. |
| `policies.budgets` | object |  | Limits per run. |
| `policies.budgets.maxTurnsPerRun` | integer |  | Maximum model turns in one run. With `runtime.longRunning` the limit is for each sandbox, the default is 1000, and 15 counts as not set. Without it, 1000 together with a `sandboxTimeoutSec` of 28800 counts as not set. Default `15`. |
| `policies.budgets.sandboxTimeoutSec` | integer |  | Time limit for one run's sandbox, in seconds. With `runtime.longRunning` the default is 28800 (8 hours), 120 counts as not set, and time spent waiting for a person or the app doesn't count. Default `120`. |
| `policies.toolRules` | object[] |  | Rules for tool calls. Order does not matter: the most severe matching rule wins. Workspace rules and the workspace default act as a floor the agent cannot lift. |
| `policies.toolRules.id` | string |  | Rule id. |
| `policies.toolRules.pattern` | string | yes | Tool name pattern with `*` and `?`, e.g. `github__delete_*` or `github:*`. |
| `policies.toolRules.command` | string |  | Limits a rule for `workspace:bash` to the commands that match, e.g. `git push`. `*` and `?` work here too, and `git push` also matches with arguments. |
| `policies.toolRules.action` | string | yes | What happens when the rule matches. One of `allow`, `warn`, `approve`, `block`. |
| `policies.toolRules.reason` | string |  | Shown to the user and in the trace. |
| `policies.toolRules.scope` | string |  | Set by the control plane (`workspace` or `agent`). Values in a stored spec are ignored. |
| `policies.toolRules.enabled` | boolean |  | Set false to keep a rule without applying it. Default `true`. |
| `policies.allowedTools` | string[] |  | If set, only tools matching these patterns can run. |
| `policies.blockedTools` | string[] |  | Tools matching these patterns never run. |
| `policies.defaultAction` | string |  | Action for tools no rule matches. The workspace default applies if it is stricter. One of `allow`, `warn`, `approve`, `block`. Default `allow`. |
| `policies.checks` | object[] |  | Commands that yaaf runs in the sandbox when the agent is finished with a task of a [piece of work](../docs-site/guides/work.md), such as the tests. If one fails, the agent gets its output and goes on. Other runs don't use them. They need the `docker`, `kubernetes` or `gke-gvisor` driver. |
| `policies.checks.name` | string | yes | What the check is called. |
| `policies.checks.command` | string | yes | A shell command. It passes if it exits with 0. |
| `policies.checks.path` | string |  | The folder in the workspace to run it in. By default the repository's folder if the agent has exactly one, or else the workspace. |
| `policies.checks.timeoutSec` | integer |  | Seconds after which the check is stopped and counts as failed, 3600 at most. The run's `sandboxTimeoutSec` still applies. Default `600`. |
| `policies.workspaceDefaultAction` | string |  | Set by the control plane at run time. Values in a stored spec are ignored. |
| `channels` | object |  | Where the agent may be reached. Channel routing is configured in Studio (Channels). *Reserved.* |
| `channels.web` | boolean |  | Web and API. |
| `channels.slack` | boolean |  | Slack. |
| `channels.teams` | boolean |  | Microsoft Teams. |

Fields marked *reserved* are accepted and stored but not acted on yet.
