# @yaaf-ai/client

Put a [yaaf](https://github.com/kimayatech/yaaf) agent in any JavaScript app and draw the interface yourself. The SDK keeps the user's session, sends messages, streams replies, holds the state of the conversation and lets the agent call functions in your app.

It works with any framework or none, has no dependencies and is under 10 KB gzipped. If you use React and want a finished chat, use [`@yaaf-ai/react`](https://github.com/kimayatech/yaaf/tree/main/ui-kit), which is built on this package.

```bash
npm install @yaaf-ai/client@next
```

## 1. Your server: give the user a session

```ts
import { createYaafServer } from "@yaaf-ai/client/server";

const yaaf = createYaafServer({
  baseUrl: process.env.YAAF_URL, // e.g. https://agents.example.com
  apiKey: process.env.YAAF_API_KEY, // a developer key
});

// POST /api/yaaf-session, behind your own sign-in
const session = await yaaf.createSession({ endUserId: user.id, agentIds: [AGENT_ID] });
// Send it with Cache-Control: no-store
```

A session lasts an hour and reaches only this user's conversations with these agents. Take `user.id` from your own session, never from the request body. Your endpoint uses cookies, so also check the request's `Origin`, as [the example's server](https://github.com/kimayatech/yaaf/tree/main/examples/embed-javascript/server.mjs) does.

If your customers are companies, also pass `accountId`, your id for the company this user belongs to. Users of different accounts share nothing, and each account can have its own limits. See [customer accounts](https://github.com/kimayatech/yaaf/blob/main/docs-site/guides/customer-accounts.md).

If browsers reach yaaf at another address than your server does, pass it as `publicUrl`. Add `environment: "dev"` to `createSession` to run the agent's `dev` version.

A backend in another language can call `POST /v1/auth/end-user-token` and return `{ baseUrl, token }`.

The same object starts work nobody is watching:

```ts
const run = await yaaf.createRun(AGENT_ID, { prompt: "Summarize yesterday's tickets", environment: "prod" });
const now = await yaaf.getRun(run.id); // status, and finalText once it has finished
await yaaf.cancelRun(run.id);
```

`createRun` returns at once. It also takes `threadId`, `endUserId`, `accountId` and `repositories`. See [background runs](https://github.com/kimayatech/yaaf/blob/main/docs-site/guides/background-runs.mdx).

## 2. Your page: open a conversation

```js
import { createYaaf } from "@yaaf-ai/client";

const yaaf = createYaaf({
  getSession: async () => {
    const res = await fetch("/api/yaaf-session", { method: "POST" });
    if (!res.ok) throw new Error("Sign in again");
    return res.json();
  },
});

const chat = yaaf.chat({ agentId: "agt_..." });

chat.subscribe((state) => render(state));
await chat.send("What changed since yesterday?");
```

The SDK calls `getSession` when it needs a session: at the start, before a token ends, and when yaaf refuses one. It keeps the token in memory only.

To continue a conversation, keep `state.threadId` and pass it next time: `yaaf.chat({ threadId })`. `yaaf.threads.list({ agentId, limit, offset })` returns the user's own conversations, latest first.

Call `chat.destroy()` when the user leaves the conversation. The agent finishes its work, and opening the thread again shows the result.

## State

`chat.getSnapshot()` returns the current state, and `chat.subscribe(listener)` calls you with each new one. A snapshot is never changed, only replaced, and parts that didn't change keep their identity. That fits a Vue `shallowRef`, a Svelte store, an Angular signal or React's `useSyncExternalStore` as it is.

| Field | What it holds |
| --- | --- |
| `status` | `idle`, `working` while the agent runs, or `waiting` when it needs the user |
| `connection` | `idle` before the first message, `connecting`, `open`, `reconnecting`, `paused` in a hidden tab, or `closed` when yaaf refused it |
| `threadId` | The conversation's id, or `null` before the first message |
| `turns` | Each message of the user (`userText`, `userFiles`) with what the agent did about it: `assistantText`, `reasoningText`, `tools`, `status`, `error` and more |
| `outgoing` | Messages that aren't in `turns` yet, as `sending` or `failed` |
| `pending` | What waits right now: `approvals`, `authRequests` and `actions` |
| `files` | Files in the conversation's workspace |
| `error` | The last error, as `{ code, message, retryAfter }`, or `null` |

Text from an agent is untrusted. Render it as text, or sanitize the HTML you make from its Markdown.

## Methods

| Method | What it does |
| --- | --- |
| `send(text, { files })` | Sends a message, after uploading the files |
| `retry(messageId)`, `discard(messageId)` | Sends a failed message again, or removes it from `outgoing` |
| `stop()` | Stops the agent. What it has written stays, and the turn's `status` becomes `cancelled` |
| `approve(callId, { editedArgs, reason })`, `reject(callId, reason)` | Answers a tool call that waits for approval |
| `connectAccount(provider)` | Opens the sign-in window for an account the agent needs. Call it from a click. |
| `upload(file)`, `download(name)`, `refreshFiles()` | Works with the conversation's files |
| `runAction(callId)`, `resolveAction(callId, output)` | Answers an [in-app action](#in-app-actions) yourself |
| `reconnect()`, `dismissError()`, `destroy()` | |

An agent can leave its approvals to your team (`policies.approvals.approvers: "staff"`). Its waiting calls then have `approvers: "staff"` in `pending.approvals`, and `approve` and `reject` with an end-user token fail with the code `staff_approval`. Don't offer buttons for those: say that the call waits for the team.

`send`, `retry`, `stop`, `approve`, `reject`, `upload`, `download` and the action methods don't throw. They resolve to `{ ok: true, value }` or `{ ok: false, error }`, and the error is also in the state.

The SDK sends messages, files and action results again when yaaf is briefly unreachable. Messages go out one at a time, in the order you sent them. Each message has an id, so yaaf never runs it twice. A dropped stream resumes after the last event it got.

### Error codes

| `code` | Meaning |
| --- | --- |
| `session` | `getSession` failed. The SDK keeps trying. |
| `token_invalid` | yaaf refused a new token too |
| `run_limit` | A run limit was reached. Wait `retryAfter` seconds. `scope` says whether it is the `user`'s or their `account`'s. |
| `budget_reached` | A monthly budget is spent. `scope` says whether it is the user's `account`'s or the `workspace`'s. |
| `busy` | yaaf is restarting or has too many turns waiting |
| `not_deployed`, `agent_archived` | The agent has no version in this environment, or was archived |
| `not_found` | The conversation doesn't exist or belongs to someone else |
| `staff_approval` | Only the workspace's team can answer this approval |
| `network` | yaaf can't be reached |

There may be new codes later. Show `message` for the ones you don't know.

## In-app actions

An agent can call functions in the page it's embedded in, for example to open a record or fill in a form. Declare the action in the agent's spec, so that it's versioned and reviewed with the rest:

```json
{
  "tools": {
    "appActions": [
      {
        "name": "open_record",
        "description": "Open a customer on the page the user is looking at.",
        "inputSchema": {
          "type": "object",
          "properties": { "id": { "type": "string" } },
          "required": ["id"]
        }
      }
    ]
  }
}
```

Then pass the function:

```js
const chat = yaaf.chat({
  agentId: "agt_...",
  actions: {
    async open_record({ id }, { signal }) {
      const customer = await openCustomer(id, { signal });
      return `Opened ${customer.name}`;
    },
  },
});
```

The agent gets what the function returns, as text or JSON of up to 256 KB. If it throws, the agent is told that the action failed and gets the error's message.

- The arguments come from a model. Check them, and check what the user is allowed to do, as you would for a request from the user.
- The agent is offered only actions that your page passed. A conversation in Slack or a scheduled run gets none.
- [Tool rules](https://github.com/kimayatech/yaaf/blob/main/docs-site/guides/tool-rules.mdx) apply to an action as `app:open_record`, so you can require an approval first.
- The chat that sent the message runs the action, once. After a reload, or in another tab, it waits in `state.pending.actions` until you call `runAction(callId)`.
- yaaf waits 60 seconds for the result, or as long as the action's `timeoutSec` says. Then, or when the run ends, `signal` is aborted.

## More options

- `createYaaf({ session })` takes a fixed session. Replace it with `yaaf.setSession(session)`.
- `createYaaf({ fetch })` replaces the global `fetch`.
- `yaaf.chat({ onEvent })` gets every [event](https://github.com/kimayatech/yaaf/blob/main/docs/events.md) as it arrives, also types this version doesn't know.
- `reduceEvents(events)` turns stored events into turns, for example on your server.

The package's `fixtures/` folder has recorded conversations with the turns they should produce, for testing a client in another language.

Complete apps: [plain JavaScript](https://github.com/kimayatech/yaaf/tree/main/examples/embed-javascript) and [Vue](https://github.com/kimayatech/yaaf/tree/main/examples/embed-vue).
