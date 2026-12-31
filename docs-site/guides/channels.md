# Slack and Teams

The same agents can answer in Slack and Microsoft Teams. Each Slack thread or Teams conversation becomes a yaaf thread. Approvals and account connections appear as buttons in the chat.

Channels run the agent's `prod` version, so promote one first. Each workspace connects its own Slack and Teams apps, and setting one up needs the `admin` role there.

## Slack

1. At [api.slack.com/apps](https://api.slack.com/apps), create an app from scratch in your Slack workspace.
2. Under **OAuth & Permissions**, add the bot scopes `app_mentions:read`, `chat:write`, `im:history` and `im:write`. Install the app and copy the bot token, which starts with `xoxb-`.
3. In Studio, open **Channels → Slack → Set up** and follow the steps. Choose how Slack reaches yaaf:

| | HTTP | Socket Mode |
| --- | --- | --- |
| Use it when | yaaf has a public HTTPS address, as yaaf Cloud does | yaaf is on a laptop or a private network |
| You also need | The app's signing secret | An app-level token with `connections:write`, which starts with `xapp-` |
| Request URLs for events and interactivity | Shown in the setup steps | Not needed |

4. Subscribe the app to the bot events `app_mention` and `message.im`.
5. Mention the bot in a channel, or send it a direct message.

## Microsoft Teams

1. In the Teams Developer Portal or Azure Bot Service, register a bot. Create a client secret and copy the app ID and the secret's value.
2. Set the bot's messaging endpoint to the address shown under **Channels → Microsoft Teams → Set up**.
3. Add the bot to a Teams app and install it for your team.
4. In Studio, open **Channels → Microsoft Teams → Set up** and enter the app ID and password. For a single-tenant bot, also enter the directory (tenant) ID.

yaaf checks each request against Microsoft's signing keys, or those of the **OpenID metadata URL** if you set one. In the home workspace of your own control plane, the **Enforce RS256 JWKS verification** switch controls this check. Leave it on unless you test with a local emulator. With the switch off, replies go only to public addresses, so to get them in the emulator also start the control plane with `YAAF_ALLOW_PRIVATE_PROBES=1`.

## Use different agents in different channels

The default agent answers everywhere. To send one channel to another agent, open **Channels → Routing → Edit links** and add the channel's ID. In Slack that looks like `C0123ABCD`, and you'll find it under the channel's details. In Teams, use a channel or team ID such as `19:…@thread.tacv2`.

## Send approvals to a Slack channel

A run that a message in Slack started asks for approval in its own conversation. Other runs, such as scheduled ones and those your app starts, aren't followed by a conversation in Slack. That includes a run your app starts in a thread that began in Slack. To have them ask in a channel, open **Channels → Approvals in Slack**, enter the channel's ID and save. Invite the bot to that channel first: when you save, the bot posts one line there, and the save is refused if Slack doesn't take it.

When such a run waits for a person, yaaf posts the tool's name, the agent and the arguments there, with **Approve** and **Reject** buttons. After an answer, from Slack or from the [Approvals page](background-runs.mdx#when-a-run-needs-approval), the message shows the outcome and loses its buttons. For a shell command, the message shows the command. After about 2,000 characters the text is cut off, and the message says so.

An agent whose approvals only [your team can answer](tool-rules.mdx#who-can-approve) always asks in this channel, also when its run started in Slack. The conversation with the agent only says that the call is waiting.

If yaaf restarts while a request waits and the request then ends, its message keeps its buttons until someone presses one. The press removes them if the app may read the channel's history (the `channels:history` scope, or `groups:history` for a private channel). Without that, the person who pressed gets a private note and the message stays as it is.

Anyone in the channel can answer, so use a private channel with the people who may approve. The audit log records the Slack user ID of whoever pressed the button. The call also stays on the Approvals page, and `approval.required` still goes to your webhooks.

## Runs that take long

A Slack or Teams conversation follows its run until it ends, also while the run waits for someone to approve a call or connect an account. If yaaf restarts in the meantime, it says in the conversation that the answer won't appear there. A [long-running](../../docs/agent-spec.md) run goes on after the restart, and its answer is in Studio. Calls that need approval from then on are posted to the approvals channel, if you set one.

## Webhook addresses

Each workspace has its own addresses, and Studio shows the full ones:

| | Home workspace | Any other workspace |
| --- | --- | --- |
| Slack events | `/v1/channels/slack/events` | `/v1/channels/slack/<workspace ID>/events` |
| Slack interactivity | `/v1/channels/slack/interactions` | `/v1/channels/slack/<workspace ID>/interactions` |
| Teams messages | `/v1/channels/teams/messages` | `/v1/channels/teams/<workspace ID>/messages` |

## Disconnect an app

**Channels → Disconnect** deletes the app's credentials and channel links from yaaf. Agents stop answering there, and past threads stay.

## Who the user is

In Slack, a person's end-user id is `slack:` followed by their Slack user ID. Their memory and connected accounts there are separate from those in your app.
