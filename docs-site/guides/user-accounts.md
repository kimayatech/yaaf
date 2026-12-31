# Connect users' accounts

Some tools should act as the person in the conversation: their inbox, their repositories, their calendar. With `end-user-oauth`, each user connects their own account the first time an agent needs it.

For a tool that should act as your company for everyone, connect [one account for the whole workspace](tools.md#one-account-for-the-whole-workspace) instead.

## What the user sees

1. The agent calls a tool that needs the user's account.
2. The run pauses, and the chat shows a prompt to connect.
3. The user signs in with the provider in a new window.
4. The window closes, and the same run continues.

The next time, the call goes straight through.

![The connect prompt in the chat, asking the user to connect their GitHub account.](../src/assets/connect-account.webp)

## Set up a provider

A workspace admin sets this up once for each provider, on yaaf Cloud or on a server you host.

1. In Studio, open **Integrations → OAuth providers** and choose **Register OAuth provider**. Copy the redirect URL shown there.
2. In the provider's developer settings, create an OAuth app and add that redirect URL to it.
3. Back in Studio, paste the app's client ID and secret and choose **Register**.

Templates for GitHub, Google, Slack, Linear, Notion, Jira and Microsoft 365 fill in the URLs and some starting scopes. For any other OAuth 2.0 provider, enter its authorization and token URLs yourself.

The app belongs to your workspace. Other workspaces can't see or use it, and your users see your app's name when they sign in with the provider. If the provider isn't one of the templates, yaaf first shows them your workspace's name and the address they're going to. If you replace the app with another one, users connect again the next time an agent needs their account.

### On a server you host

The control plane has to know its public address to build the redirect URL. Set `YAAF_PUBLIC_URL`, for example `https://agents.example.com`.

Apps registered in the home workspace are shared: every workspace can use them, and one with an app of the same name uses its own instead. Shared apps have the redirect URL `https://<your yaaf address>/v1/oauth/callback`. Apps of other workspaces have `https://<your yaaf address>/v1/oauth/workspaces/<workspace id>/callback`, and their URLs must be public `https` addresses.

## Use it in an agent

```json
{
  "name": "github",
  "url": "https://api.githubcopilot.com/mcp/",
  "auth": { "type": "end-user-oauth", "provider": "github", "scopes": ["repo"] }
}
```

`provider` is the name you gave the OAuth app. Ask for the narrowest scopes that work.

## Where tokens go

yaaf encrypts each user's tokens and ties them to the end-user id your server supplied, and to the [customer account](customer-accounts.md) if you name one. The tool proxy adds the token to the outgoing request. It never enters the worker, the prompt or the trace.

Because tokens are tied to that id, use a stable one from your own user table, and mint tokens only after you've checked who is signed in.

## If you build your own chat

Listen for `interrupt.auth_required` on the [event stream](../../docs/events.md) and open its `connectUrl`. The run continues by itself once the user finishes, and you'll see `interrupt.auth_resolved`.
