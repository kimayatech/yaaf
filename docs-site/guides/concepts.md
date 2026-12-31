# Concepts

## Agent

An agent is a JSON document. It names a harness and a model, and describes the instructions, tools and policies. You can edit it in Studio, push it from the CLI or send it to the API: all three change the same document. See the [agent spec](../../docs/agent-spec.md).

## Version and environment

Publishing an agent creates a new version. Versions never change afterwards.

An agent has two environments, `dev` and `prod`, and each points at one version. Publishing moves `dev`. Moving `prod` is a separate step called promoting. To roll back, promote an older version.

Who sends the message decides which version runs:

| Sender | Version |
| --- | --- |
| An end user in your app | `prod`, unless your server minted the token for `dev` |
| Slack or Teams | `prod` |
| A developer in Studio or with an API key | The latest, unless the request names an environment |

If nothing has been promoted to `prod`, requests for it fail with a 409 that says so.

## Harness

A harness is the loop around a model: it builds the prompt, calls tools, manages context and recovers from errors. Model makers publish their own as agent SDKs. yaaf runs those SDKs rather than replacing them. See [Harnesses and models](harnesses.md).

## Thread

A thread is one conversation between an agent and an end user. yaaf keeps its own record of every thread, separate from any harness, so a different harness can continue the conversation.

## Run

A run is one turn: a message comes in, and the agent works until it answers. A run records its status, its events, tokens and an estimated cost. It can pause while it waits for an approval or for the user to connect an account.

## End user

An end user is a person using your product. You choose the id, and it ties together that person's threads, memory and connected accounts. End users never sign in to yaaf: your server [mints a token](embed.mdx) for them.

If your users belong to companies or teams, name that [customer account](customer-accounts.md) as well. The same user id in two accounts is two people.

## Control plane and agent plane

The **control plane** serves the API and Studio, and stores agents, threads and credentials. The **agent plane** runs the harnesses. They're one process by default. You can run agent planes in other networks and connect them to the same control plane. See [Architecture](../../docs/architecture.md).

## Workspace

A workspace holds agents, threads, runs, members, API keys, model provider keys, the MCP server catalog, Slack and Teams apps, OAuth apps, tool rules and clusters. One control plane can serve several, grouped into organizations. An organization can have its own [single sign-on](single-sign-on.md). The server's own sign-in and the embedded cluster are shared by all workspaces, and only admins of the first workspace, called the operator workspace, can change those. OAuth apps registered there can be used by every workspace.
