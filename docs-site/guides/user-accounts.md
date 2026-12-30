# Connect users' accounts

Some tools should act as the person in the conversation: their inbox, their repositories, their calendar. With `end-user-oauth`, each user connects their own account the first time an agent needs it.

## What the user sees

1. The agent calls a tool that needs the user's account.
2. The run pauses, and the chat shows a prompt to connect.
3. A new window opens on a yaaf page that names the end-user id the account will be linked to. The user continues, and signs in with the provider.
4. The window closes, and the same run continues.

The next time, the call goes straight through.

![The connect prompt in the chat, asking the user to connect their GitHub account.](../src/assets/connect-account.webp)

## Set up a provider

Register an OAuth app with the provider first. Use this as the callback URL:

```text
https://<your yaaf address>/v1/oauth/callback
```

Then add the app in Studio under **Integrations**. This needs the `admin` role in the control plane's home workspace, so it works when you host yaaf yourself, not on yaaf Cloud. Templates for common providers, including GitHub, Google, Slack, Linear, Notion and Jira, fill in the URLs, so you only need the client ID and secret. For any other OAuth 2.0 provider, enter its authorization and token URLs yourself.

The control plane has to know its public address to build the callback URL. Set `YAAF_PUBLIC_URL`, for example `https://agents.example.com`.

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

yaaf encrypts each user's tokens and ties them to the end-user id your server supplied. The tool proxy adds the token to the outgoing request. It never enters the worker, the prompt or the trace.

Because tokens are tied to that id, use a stable one from your own user table, and mint tokens only after you've checked who is signed in. Users see the id when they connect an account, so pick one they can recognize if you can.

A connect link is only for the user whose chat showed it. Don't post it where others can open it: whoever continues on yaaf's page links their own account to that user. The sign-in has to finish in the browser where it was confirmed, and that browser has to accept cookies from your yaaf address.

## If you build your own chat

Listen for `interrupt.auth_required` on the [event stream](../../docs/events.md) and open its `connectUrl` in a browser window. It can't be shown in an iframe. The run continues by itself once the user finishes, and you'll see `interrupt.auth_resolved`.
