# Build agents from an AI app

yaaf has an MCP server, so you can set up a workspace, and create, test and publish agents from Claude, ChatGPT or another app that supports remote MCP servers.

## Connect an app

1. In Studio, open **Developers → Connected apps** and copy the address. On yaaf Cloud it's `https://app.yaaf.ai/mcp`.
2. Add it in the app as a custom connector or remote MCP server. In Claude Code:

   ```bash
   claude mcp add --transport http yaaf https://app.yaaf.ai/mcp
   ```

   Then run `claude mcp login yaaf`.

3. The app opens yaaf in your browser. Sign in, choose a workspace and what the app can do, and select **Allow**.

The app must identify itself with a client ID metadata document. yaaf doesn't support dynamic client registration.

If you run your own control plane, see [Self-hosting](../../docs/self-hosting.md#connect-ai-apps-mcp) for what it needs.

## What the app can do

| Tool | What it does | Permission |
| --- | --- | --- |
| `get_setup_status` | Shows your role, the connected model providers and the next step | Read |
| `list_models` | Lists harnesses and models, and which are ready | Read |
| `list_agents` | Lists the workspace's agents | Read |
| `get_agent` | Shows an agent's instructions, model, tools and versions | Read |
| `get_run` | Shows a run's status and tool calls, and for a test or an eval the reply | Read |
| `list_runs` | Lists recent runs with their status, error and cost, without what was said | Read |
| `get_eval` | Shows an eval's pass counts and the cases that failed | Read |
| `list_tool_servers` | Lists the MCP servers added to the workspace in Studio | Read |
| `get_embed_code` | Returns the code to put an agent's chat on your site | Read |
| `create_agent` | Creates an agent in dev | Build |
| `update_agent` | Saves a new version of an agent and puts it in dev | Build |
| `test_agent` | Sends a message to the dev version of an agent and returns the reply | Build |
| `run_eval` | Sends test messages to one or more versions and checks the replies | Build |
| `publish_agent` | Puts a version in prod, or goes back to an older one | Publish |

Tests and evals are real runs. They use your model provider, and the agent can use its tools.

You add model keys and tool servers, approve an agent's tool calls and delete agents in Studio. The tools give you the link when you need one. An app can give an agent a tool server that's already in the workspace, but it can't add a new one.

An app sees the agent's replies in tests and evals. It doesn't see your users' conversations: for those, `list_runs` and `get_run` give the status, cost and tool names, and a link to the run in Studio.

## Access

- The app acts as you in the one workspace you chose, with the role you have there at the time. The Build permission doesn't let a viewer create agents.
- Publish is off unless you turn it on when you connect the app, and only an admin of the workspace can.
- Tests from an app run as a test user of your own, apart from Studio's test chats. The agent can't use an account that someone else connected while testing.
- The audit log names you, the app and the host the app identified itself with.
- To end a connection, select **Disconnect** under **Developers → Connected apps**. Admins can disconnect anyone's app in their workspace. A connection also ends when you lose access to the workspace, or after 30 days without use.

## Try it

- "Check my yaaf workspace and tell me what's left to set up."
- "Create an agent that answers questions about our return policy, then test it with three questions."
- "Run an eval that compares the dev and prod versions of my support agent."

## If something doesn't work

- **The agent gives scripted replies.** It uses the demo harness, which `create_agent` picks when no model provider is connected. Add a key under **Integrations → Model providers** in Studio, then ask the app to change the agent's harness.
- **The app can't publish.** Publish has to be turned on when an admin connects the app. Disconnect it and connect it again, or publish the version in Studio.
- **A test is waiting for you.** The agent called a tool that needs approval, or an account that isn't connected. Open the run's link to answer it.
- **The app can't find a tool server.** An admin adds it under **Integrations** in Studio first.

## Use an API key instead

A client that can send its own headers can use an API key and skip the sign-in:

```bash
claude mcp add --transport http yaaf https://app.yaaf.ai/mcp --header "X-Yaaf-API-Key: $YAAF_API_KEY"
```

It gets all three permissions, within the key's role and workspace.
