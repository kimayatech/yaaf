# Events

Every harness (Claude Agent SDK, OpenAI Agents SDK, Pi, Gemini) reports what it
does as the same canonical events, defined in `protocol/protocol.go`. You read
them three ways:

- live, from `GET /v1/threads/{threadId}/stream` (Server-Sent Events);
- after the fact, from `GET /v1/threads/{threadId}/events?afterSeq=N` or
  `GET /v1/runs/{runId}/events`;
- as summaries, from [webhooks](#webhooks).

## Envelope

```json
{
  "id": "evt_…",
  "seq": 42,
  "runId": "run_…",
  "threadId": "thr_…",
  "agentId": "agt_…",
  "harness": "claude-agent-sdk",
  "model": "claude-sonnet-5-5",
  "type": "message.delta",
  "timestamp": "2026-12-16T10:00:00Z",
  "payload": { "delta": "Hello" }
}
```

`seq` increases within a thread. The SSE stream sends it as the event id, so a
reconnecting client resumes with `Last-Event-ID` (or `?afterSeq=`) and misses
nothing.

## Event types

| Type | When | Payload |
| --- | --- | --- |
| `run.started` | A run begins | `prompt`, `harness`, `model`; `messageId` when the client sent one; `switched` and `fromHarness` when the harness changed since the last turn |
| `handoff.applied` | The thread switched harness and history was carried over | `fromHarness`, `toHarness`, `messageCount` |
| `message.delta` | Streamed assistant text | `delta` |
| `reasoning.delta` | Streamed reasoning, where the harness exposes it | `delta` |
| `message.completed` | The assistant message is complete | `text` |
| `tool.call.started` | A tool call begins | `callId`, `toolName`, `args` |
| `tool.call.result` | A tool call returned | `callId`, `toolName`, `output`, `isError` |
| `interrupt.approval_required` | A tool call waits for a person | `callId`, `toolName`, `args`, `reason`, and `approvers` (`staff`) when only the workspace's team can answer |
| `interrupt.approval_resolved` | The approval was answered | `callId`, `toolName`, `approved`, `reason` |
| `interrupt.action_required` | The agent calls an [in-app action](../clients/js/README.md#in-app-actions) and waits for the app | `callId`, `toolName` (`app:<name>`), `name`, `args`, `timeoutSec` |
| `interrupt.action_resolved` | The app answered, or didn't in time | `callId`, `toolName`, `name`, `isError`, and `reason` when no answer came |
| `interrupt.auth_required` | A tool needs the end user to connect an account | `provider`, `toolName`, `connectUrl`, `scopes` |
| `interrupt.auth_resolved` | The account was connected | `provider` |
| `policy.warning` | Policy changed the run without stopping it (for example a tool removed) | `toolName`, `action`, `reason`, and `source`, `pattern`, `args` when a rule matched |
| `policy.blocked` | Policy stopped a tool call, the sandbox tried to reach a host that its environment doesn't allow, or a push was refused | `toolName`, `action`, `reason`, `source`, `pattern`, `args`. For a host, `toolName` is `network` and `host` names it, once per run. For a push, `toolName` is `git` and `repository` names the repository |
| `artifact.created` | The agent wrote a file to its workspace | `name` (path in the workspace), `sizeBytes` |
| `usage.metrics` | Token counts. A run can send several, one after each model call: add them up for the run's total | `inputTokens`, `outputTokens`, and `cacheReadTokens` and `cacheWriteTokens` when the provider's prompt cache served or stored some of the input. `inputTokens` includes both |
| `environment.setup` | The packages and the setup script of the agent's sandbox environment are being installed. This happens before the first run that needs them | `environment` (its name), `status` (`started`, `completed` or `failed`), and `durationMs` at the end |
| `repository.checked_out` | A Git repository is ready in the agent's workspace. Sent when it was cloned, not on later runs that find it there | `repository` (its URL), `path` (the folder), `branch`, `commit`, `durationMs` |
| `repository.pushed` | The agent pushed to a branch of one of its Git repositories | `repository`, `branch`, `commit`, `created` when the branch is new, or `deleted` instead of `commit` |
| `repository.pull_request_opened` | The agent opened a pull request on GitHub | `repository`, `url`, `title`, `head`, `base` |
| `check.completed` | One of the agent's checks ran, at the end of a turn for a [piece of work](../docs-site/guides/work.md) | `name`, `command`, `passed`, `output`, `durationMs` |
| `run.resumed` | A [long-running](agent-spec.md) run goes on in a new sandbox because its last one stopped, or because the server or agent plane it ran on did. A tool call that was in progress gets no result, and the agent may make it again | `sandbox`, how many the run has had, and `newServer`, true when another server goes on with a run on the built-in cluster |
| `message.user` | The user sent a message to a long-running run while it was working (`POST /v1/runs/{runId}/messages`) | `messageId`, `text` |
| `run.completed` | The run finished | `finalText` |
| `run.failed` | The run failed | `error` |
| `run.cancelled` | Someone stopped the run | `finalText`: what the agent had written by then, which may be empty |

A run ends with one of `run.completed`, `run.failed` and `run.cancelled`.

Stop a run with `POST /v1/runs/{runId}/cancel`. It takes a developer key, or the
end-user token of the thread's own user. The answer is the run: `cancelled` once it has
stopped, or as it ended if it had already finished. A status of 202 means yaaf is still
stopping it. A cluster you connected yourself is told to end the run. If it runs a yaaf
version from before this endpoint, its agent stops the next time it reports something,
so a long tool call can run to its end first.

Resolve an approval with `POST /v1/runs/{runId}/approvals/{callId}` and body
`{"approved": true}`. Answer an in-app action with
`POST /v1/runs/{runId}/actions/{callId}` and body `{"output": …}`, or
`{"output": "why it failed", "isError": true}`.

## Compatibility

The event stream is versioned with the API (`/v1`). Within v1:

- Existing types keep their meaning, and existing payload fields keep their
  name and type.
- New event types and new payload fields may be added at any time. Clients
  must ignore types and fields they don't know.
- Harness-specific details appear only as extra payload fields; nothing a
  client needs to render a conversation is harness-specific.

A change that breaks these rules ships as a new API version, with the old one
kept for at least one minor release.

## Webhooks

Webhooks deliver summaries of the events an application usually reacts to
without holding a stream open. Subscribe with `POST /v1/webhooks` (see
`docs/openapi.yaml`); the response contains the signing secret once.

| Webhook event | Fired when | `data` |
| --- | --- | --- |
| `run.completed` | A run finished | the run: `runId`, `threadId`, `agentId`, `version`, `endUserId`, `accountId` (empty without a [customer account](../docs-site/guides/customer-accounts.md)), `harness`, `model`, `status`, `finalText`, token counts, `costUsd`, `durationMs` |
| `run.failed` | A run failed | as above, with `error` |
| `run.cancelled` | Someone stopped a run | as `run.completed`; `finalText` is what the agent had written. Not in the default subscription |
| `approval.required` | A tool call waits for approval | `runId`, `threadId`, `agentId`, `callId`, `toolName`, `args` |
| `approval.resolved` | An approval was answered (API, Studio, Slack or Teams) or timed out | `runId`, `threadId`, `agentId`, `callId`, `toolName`, `approved`, `reason` |
| `member.signed_up` | Someone signed in for the first time, by [open signup](self-hosting.md#open-signup) or from an allowed domain. Only the operator workspace can subscribe | `memberId`, `email`, `name`, `workspaceId`, `workspaceName`, `orgId`, `role`, `source` (`signup` or `sso`), `signedUpAt` |
| `member.invited` | An admin invited someone who hasn't joined yet, or invited them again. yaaf sends no email itself, so use this to tell them. Sent at most once a day for each person and 50 times a day for an organization. With open signup, strangers choose these names and addresses: check them before you put them in an email. `invitedBy` is empty for an API key. Only the operator workspace can subscribe | `memberId`, `email`, `role`, `invitedBy`, `workspaceId`, `workspaceName`, `orgId`, `orgName` |

Each delivery is a `POST` with:

- body `{"id", "type", "createdAt", "tenantId", "data"}`;
- `X-Yaaf-Event`: the event type;
- `X-Yaaf-Delivery`: the delivery id, the same as the body's `id`;
- `X-Yaaf-Signature: t=<unix seconds>,v1=<hex>`, where `v1` is
  HMAC-SHA256 of `"<t>.<raw body>"` keyed by the secret.

Verify the signature over the raw body before parsing it, and reject old
timestamps (five minutes is a good window). Failed deliveries (network errors,
5xx, 408 and 429) are retried after 1, 5 and 30 seconds, so delivery is at
least once: de-duplicate on `X-Yaaf-Delivery`. Approval events use an id
derived from the run and call, so a repeat of the same approval has the same id.

```js
import crypto from "node:crypto";

function verifyYaafSignature(rawBody, header, secret) {
  if (!header || !secret) return false;
  const parts = Object.fromEntries(header.split(",").map((p) => p.trim().split("=")));
  // Reject a missing or non-numeric timestamp: NaN would pass the age check.
  if (!/^\d+$/.test(parts.t ?? "")) return false;
  if (Math.abs(Date.now() / 1000 - Number(parts.t)) > 300) return false;
  const expected = Buffer.from(crypto.createHmac("sha256", secret).update(`${parts.t}.${rawBody}`).digest("hex"));
  const got = Buffer.from(parts.v1 ?? "");
  return got.length === expected.length && crypto.timingSafeEqual(got, expected);
}
```

Webhook URLs must be public: private, loopback and link-local addresses are
refused unless the control plane runs with `YAAF_ALLOW_PRIVATE_WEBHOOKS=1` (local
development only).
