# Slack and Teams

The same agents can answer in Slack and Microsoft Teams. Each Slack thread or Teams conversation becomes a yaaf thread. Approvals and account connections appear as buttons in the chat.

Channels run the agent's `prod` version, so promote one first. Setting up a channel needs the `admin` role.

## Slack

1. At [api.slack.com/apps](https://api.slack.com/apps), create an app from scratch in your Slack workspace.
2. Under **OAuth & Permissions**, add the bot scopes `app_mentions:read`, `chat:write`, `im:history` and `im:write`. Install the app and copy the bot token, which starts with `xoxb-`.
3. In Studio, open **Channels → Slack → Set up** and follow the steps. Choose how Slack reaches yaaf:

| | HTTP | Socket Mode |
| --- | --- | --- |
| Use it when | yaaf has a public HTTPS address | yaaf is on a laptop or a private network |
| You also need | The app's signing secret | An app-level token with `connections:write`, which starts with `xapp-` |
| Events URL | `https://<your yaaf address>/v1/channels/slack/events` | Not needed |
| Interactivity URL | `https://<your yaaf address>/v1/channels/slack/interactions` | Not needed |

4. Subscribe the app to the bot events `app_mention` and `message.im`.
5. Mention the bot in a channel, or send it a direct message.

## Microsoft Teams

1. In the Teams Developer Portal or Azure Bot Service, register a bot. Create a client secret and copy the app ID and the secret's value.
2. Set the bot's messaging endpoint to `https://<your yaaf address>/v1/channels/teams/messages`.
3. Add the bot to a Teams app and install it for your team.
4. In Studio, open **Channels → Microsoft Teams → Set up** and enter the app ID and password. Turn on **Enforce RS256 JWKS verification** so only Microsoft can call the endpoint.

## Use different agents in different channels

The default agent answers everywhere. To send one channel to another agent, open **Channels → Routing → Edit links** and add the channel's ID. In Slack that looks like `C0123ABCD`, and you'll find it under the channel's details. In Teams, use a channel or team ID such as `19:…@thread.tacv2`.

## Who the user is

In Slack, a person's end-user id is `slack:` followed by their Slack user ID. Their memory and connected accounts there are separate from those in your app.
