# Tools

Agents get tools in two ways: from MCP servers you connect, and from a few that yaaf provides. Every harness sees them the same way, so you don't adapt tools per model.

## Connect an MCP server

Add a remote server to the agent's spec:

```json
{
  "tools": {
    "mcpServers": [
      {
        "name": "github",
        "url": "https://api.githubcopilot.com/mcp/",
        "auth": { "type": "end-user-oauth", "provider": "github", "scopes": ["repo"] }
      }
    ]
  }
}
```

yaaf supports MCP over streamable HTTP. Each tool's name is prefixed with the server's, so `create_issue` becomes `github__create_issue`.

To share a server between agents, an admin adds it to the catalog under **Integrations** in Studio. yaaf connects, lists the server's tools, and by default gives access only to the agents you pick.

For GitHub, Linear and Stripe, pick the server under **Start from a known server** when you add one. Studio fills in the address and the sign-in, and says which OAuth app or secret the workspace still needs. `GET /v1/mcp-gallery` returns the same list.

### Authentication

| `auth.type` | What yaaf sends |
| --- | --- |
| `none` | Nothing |
| `end-user-oauth` | The end user's own token. The first call asks them to [connect their account](user-accounts.md). |
| `workspace-oauth` | The token of one account that an admin connected for the whole workspace. Catalog servers only. |
| `workspace-secret` | A secret from the vault. Catalog servers only. |

With `workspace-secret`, `"sendIdentity": true` also tells the server [who the call is for](customer-accounts.md#tell-your-tool-servers-who-is-asking).

The credential is added by yaaf's proxy after the call leaves the worker. The model and the harness never see it.

### One account for the whole workspace

Some tools should act as your company, not as the person in the conversation: a shared GitHub organization, a support inbox, a CRM. With `workspace-oauth`, an admin signs in once and every call to the server uses that account.

1. Register the OAuth app under **Integrations > OAuth providers**, if it isn't there yet.
2. On the provider's card, choose **Connect** in the workspace account row. A yaaf page names the workspace the account will be linked to. Continue there and sign in.
3. Add the server to the catalog with **Workspace account** as its authentication, and pick the provider.

```json
{ "name": "github", "url": "https://api.githubcopilot.com/mcp/", "auth": { "type": "workspace-oauth", "provider": "github" } }
```

yaaf refreshes the token when it is about to expire. End users are never asked to sign in. If nobody has connected the account, or the provider has ended the connection, the tool call fails with a message that says an admin has to connect it. The same goes when the server answers 401 to the account's token. A server that won't even list its tools is left out of the run until then, and the agent keeps its other tools.

Agents on your own cluster use the account the same way. The cluster gets the token of an account only while it runs an agent that has a server with that account.

Only admins can connect or disconnect the account. `GET /v1/connections` lists the providers and which ones are connected, `POST /v1/connections/{provider}/connect` returns the address to sign in at, and `DELETE /v1/connections/{provider}` disconnects.

### Expose fewer tools

```json
{
  "name": "github",
  "url": "https://api.githubcopilot.com/mcp/",
  "allowedTools": ["list_*", "get_*", "create_issue"],
  "blockedTools": ["get_secret*"]
}
```

A tool that's filtered out isn't shown to the model at all. To show a tool but control its use, write a [tool rule](tool-rules.mdx).

### Servers that keep state

Some servers remember things between calls. A browser server keeps its page open, and a database server keeps a transaction. Such a server gives yaaf a session id the first time a run talks to it, in the `Mcp-Session-Id` header of the MCP protocol. yaaf sends that id with every later call of the run, so the second call sees what the first one left.

A session lasts for one run. yaaf ends it when the run ends, and the next run in the same thread starts a new one. If the server forgets a session in the middle of a run, for example after a restart, yaaf starts a new one and sends the call again. What the old session held is gone.

A server without sessions needs nothing. yaaf calls it as before.

### Servers on a private network

A server that an agent defines itself must have a public address. Put an internal server in the workspace catalog instead, where an admin vouches for it.

## In-app actions

An agent embedded in your product can call functions in the page, for example to open a record or fill in a form. List them in the spec:

```json
{
  "tools": {
    "appActions": [
      {
        "name": "open_record",
        "description": "Open a customer on the page the user is looking at.",
        "inputSchema": { "type": "object", "properties": { "id": { "type": "string" } }, "required": ["id"] }
      }
    ]
  }
}
```

Your page passes the matching functions to the [JavaScript SDK](../../clients/js/README.md#in-app-actions), or to `<YaafChat actions={...}>` in the React kit. The agent sees `app__open_record`, and [tool rules](tool-rules.mdx) call it `app:open_record`. Conversations that don't come from your page, such as Slack or a schedule, don't get these tools.

## Built-in tools

### Memory

```json
{ "tools": { "builtIn": { "memory": true } } }
```

Adds `memory_store` and `memory_search`. Memories belong to an end user (of one [customer account](customer-accounts.md), if you use them) and last across threads and harnesses. Search matches on wording by default. For semantic search, point `YAAF_EMBEDDING_URL`, `YAAF_EMBEDDING_API_KEY` and `YAAF_EMBEDDING_MODEL` at an OpenAI-compatible embeddings endpoint, and use Postgres with `pgvector`.

### Files

```json
{ "tools": { "builtIn": { "workspace": { "enabled": true } } } }
```

Gives the agent a folder that lasts as long as the thread, with tools to read, write and list files. Users can upload files into it from the chat (up to 5 MB each) and download what the agent creates.

### Shell

```json
{ "tools": { "builtIn": { "workspace": { "enabled": true, "bash": true } } } }
```

Lets the agent run commands in its sandbox, on every harness. It needs a driver that isolates runs: `docker`, `kubernetes` or `gke-gvisor`. See [runtime drivers](../../docs/self-hosting.md#runtime-drivers).

`claude-agent-sdk` uses Claude Code's own shell, `Bash`, and its file tools. A command is stopped after half of the run's `sandboxTimeoutSec`, or 2 minutes if that is shorter. Claude can ask for up to three quarters of it, or 10 minutes if that is shorter. With [`runtime.longRunning`](../../docs/agent-spec.md) a command isn't stopped but goes on in the background, after 2 minutes or the time that Claude asked for. The other harnesses get these from yaaf:

| Tool | What it does |
| --- | --- |
| `workspace_bash` | Runs a command. A command is stopped after 2 minutes, or after `timeoutSec` seconds, which can be up to 600. The next command starts in the folder where the last one ended. A server started with `&` keeps running until the turn ends. |
| `workspace_read_file` | Reads a text file, or part of it with `offset` and `limit`. |
| `workspace_write_file` | Writes a file. |
| `workspace_edit_file` | Replaces text in a file. |
| `workspace_list_files` | Lists files, all or those that match a `glob`. |
| `workspace_search_files` | Searches files with a regular expression. |

The model gets at most 30,000 characters of a command's output: the start and the end.

[Tool rules](tool-rules.mdx#rules-for-the-shell) apply to these tools too, and can ask a person before a command runs.

### Web pages

```json
{ "tools": { "builtIn": { "webFetch": { "enabled": true, "allowedHosts": ["docs.example.com", "*.example.org"] } } } }
```

Adds `web_fetch`, which reads a page at an address and gives the agent its text, with headings, links, tables and code. Long pages come in parts of 40,000 characters. It also reads JSON, Markdown and other text, but no PDFs or images. It doesn't run a page's JavaScript or sign in anywhere, and it doesn't search the web.

yaaf fetches the page, not the sandbox, so this works on every harness and every driver. Without `allowedHosts` the agent can read any public site. If it has a [sandbox environment](sandbox-environments.md), that one's network rules apply as well. Private addresses can't be reached, unless your operator allows them and the environment names the host.

A page can contain text that tries to give the agent instructions. And an agent that can read any site can also send data to it, as part of the address. If an agent works with data that must not leave, set `allowedHosts`, or use a [tool rule](tool-rules.mdx) for `web_fetch` that asks a person first.

### Other agents

```json
{ "tools": { "builtIn": { "delegateAgents": ["agt_billing", "agt_research"] } } }
```

Adds `delegate_to_agent`, which hands a task to one of the listed agents in the same workspace and returns its answer. Delegation can go three levels deep. Runs in `prod` only call the `prod` version of the other agent. If it has none, the call fails and the agent is told why, so your users never get an answer from a draft. Promote the other agent to `prod` as well as this one. Studio and `yaaf promote` warn you when one is missing.

The agent waits for the answer for two minutes, or for the other agent's `policies.budgets.sandboxTimeoutSec` if that is longer, up to 30 minutes. Give the other agent a longer limit if its tool calls wait for a person's approval. The agent that waits still has to finish within its own limit. For larger parts of a job that several agents do at the same time, start a [piece of work](work.md).

Runs outside `prod`, such as a test in Studio or an API request that leaves out `environment`, call the other agent's latest version. The exception is a test of the same version that `prod` is on, which calls the other agent's `prod` version if it has one.
