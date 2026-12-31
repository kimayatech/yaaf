# @yaaf-ai/react

React chat components, a floating `<script>` widget and a typed client for [yaaf](https://github.com/kimayatech/yaaf), the open source, model-agnostic agent platform.

The chat streams replies and reasoning, and shows tool calls, sub-agent delegation and usage. Users can upload files, download what the agent creates, connect their accounts, and approve a tool call or edit its arguments first. It works with every harness yaaf runs: Claude Agent SDK, OpenAI Agents SDK, Pi, Google ADK and Antigravity SDK.

```bash
npm install @yaaf-ai/react@next
```

React 18.2 or 19 is a peer dependency.

## Embed an agent

You need two pieces: an endpoint on **your server** that mints a short-lived end-user token, and `<YaafChat>` in **your frontend**. Your yaaf API key stays on the server.

### 1. Your server: mint a token and start a thread

```ts
// POST /api/assistant-session, behind your own sign-in
import { createYaafServer } from "@yaaf-ai/client/server";

const yaaf = createYaafServer({
  baseUrl: process.env.YAAF_URL!, // e.g. https://agents.example.com
  apiKey: process.env.YAAF_API_KEY,
});
const session = await yaaf.createSession({ endUserId: user.id, agentIds: [AGENT_ID] });

// Start the thread as the user, so it belongs to them.
const thread = await fetch(`${session.baseUrl}/v1/threads`, {
  method: "POST",
  headers: { "Content-Type": "application/json", Authorization: `Bearer ${session.token}` },
  body: JSON.stringify({ agentId: AGENT_ID }),
}).then((r) => r.json());

return { ...session, threadId: thread.id };
```

- The token is valid for an hour and only for the agents listed in `agentIds`.
- End users run the version of the agent you promoted to **prod**. Mint with `environment: "dev"` to point at the dev deployment while you build.
- `endUserId` ties a user's threads, memory and connected accounts (OAuth) together. Use your own stable user id. If your customers are companies, also send `accountId`, which keeps each [customer account](../docs-site/guides/customer-accounts.md) apart.

### 2. Your frontend: render the chat

```tsx
import { YaafChat } from "@yaaf-ai/react";
import "@yaaf-ai/react/styles.css";

export function Assistant({ session }: { session: { baseUrl: string; token: string; threadId: string } }) {
  return (
    <div style={{ height: 600 }}>
      <YaafChat
        baseUrl={session.baseUrl}
        token={session.token}
        threadId={session.threadId}
        theme="light"
        agentName="Acme assistant"
        tokens={{ "--yaaf-accent": "#4f46e5" }}
      />
    </div>
  );
}
```

A complete, runnable version of both pieces is in [`examples/embed-quickstart`](https://github.com/kimayatech/yaaf/tree/main/examples/embed-quickstart).

### Or add the floating widget with a script tag

The widget puts a launcher bubble and a slide-out chat drawer on any HTML page, without React or a bundler:

```html
<script
  src="https://agents.example.com/yaaf-widget.js"
  data-yaaf-auto="true"
  data-base-url="https://agents.example.com"
  data-agent-id="agt_..."
  data-token="END_USER_JWT"
  data-title="Assistant"
  data-position="bottom-right"
></script>
```

Or start it from your own code with `window.YaafWidget.init({ baseUrl, agentId, token, theme, position, defaultOpen })`.

The control plane serves this standalone IIFE bundle at `/yaaf-widget.js`, with `Cross-Origin-Resource-Policy: cross-origin`, when you start it with Studio (`-studio-dir` or `YAAF_STUDIO_DIR`). To host it on your own CDN, use `@yaaf-ai/react/dist/widget.iife.js`.

## `<YaafChat>` props

| Prop | Type | Notes |
| --- | --- | --- |
| `baseUrl` | `string` | The yaaf control plane URL. |
| `threadId` | `string \| null` | The thread to show. `null` renders an empty, connecting chat. |
| `token` | `string` | End-user token from your server. Required when yaaf enforces authentication. Pass a new one before it expires; the chat reconnects. |
| `theme` | `"light" \| "dark" \| "system"` | Defaults to `"dark"`. |
| `tokens` | `Record<string, string>` | CSS custom properties for white-labelling, e.g. `--yaaf-accent`. |
| `agentName` | `string` | Shown in the header. |
| `suggestedPrompts` | `string[]` | Starter prompts shown on an empty thread. |
| `placeholder` | `string` | Composer placeholder. Defaults to "Message" and the `agentName`. |
| `showRunDetails` | `boolean` | Shows each turn's harness, model, tokens and timings, harness switches and the connection state. Defaults to `false`; turn it on for internal tools. |
| `actions` | `Record<string, ActionHandler>` | Functions of your page that the agent can call as tools, by the names in the agent's `tools.appActions`. See [in-app actions](https://github.com/kimayatech/yaaf/blob/main/clients/js/README.md#in-app-actions). |
| `onEventsChange` | `(events) => void` | Every canonical event on the thread, for your own analytics or UI. |

The chat handles these events for you: streamed text and reasoning, tool calls and results, file uploads (`POST /v1/threads/{id}/attachments`), downloadable workspace artifacts (`GET /v1/threads/{id}/artifacts`), `interrupt.approval_required` (approve, reject, or edit JSON tool arguments inline before approving), `interrupt.auth_required` (connect an account in a popup), policy warnings and blocks, usage, a Stop button while the agent works, and failures with the control plane's next-step hint.

## Build your own UI

- `useYaafChat(baseUrl, threadId, turnOverrides?, token?)` gives you the turns, events, connection state, error banner, and the `sendMessage`, `stop` and `resolveApproval` actions that `<YaafChat>` renders, so you can draw your own.
- `YaafClient` is a typed client for the whole control-plane API: agents, versions and promotion, threads and runs, members and API keys, MCP servers and tool governance, model providers, fleet, usage and audit. `new YaafClient(baseUrl, tokenOrApiKey)`; use API keys only from servers.
- `subscribeThread(threadId, onEvent)` streams canonical events over SSE. The browser reconnects on its own and the server replays missed events (`Last-Event-ID`). If the server rejects the stream (for example an expired token), the state becomes `"closed"`: pass a fresh token to reconnect.

## Theming

Import `@yaaf-ai/react/styles.css` once. Every colour, radius and font comes from `--yaaf-*` custom properties (`@yaaf-ai/react/tokens.css` lists them), so you can match your brand without Tailwind or a CSS-in-JS runtime. Wrap a subtree in `<YaafTheme theme="light">` to scope a theme.

## License

Apache-2.0
