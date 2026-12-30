# Harnesses and models

An agent's `runtime` names its harness and model:

```json
{
  "runtime": {
    "harness": "claude-agent-sdk",
    "model": "claude-sonnet-5-5"
  }
}
```

## Choose a harness

| Harness | Use it for | What runs |
| --- | --- | --- |
| `claude-agent-sdk` | Anthropic models | The Claude Agent SDK |
| `openai-agents-sdk` | OpenAI models | The OpenAI Agents SDK |
| `antigravity-sdk` | Gemini models | Google's Antigravity SDK ([details](../../docs/self-hosting.md#google-harnesses)) |
| `google-adk` | Gemini models | yaaf's own loop |
| `pi` | Open models and any OpenAI-compatible endpoint | Pi |
| `demo` | Trying yaaf without a model key | Scripted replies |

`GET /v1/models` lists the harnesses on your deployment, the models for each, and whether a provider key is set. You can use any model id your provider accepts, not only the ones in the list.

## Use a new model on release day

The list starts with the models yaaf suggests. After them come the ones your provider says your key can use, read from the provider every 10 minutes. When a provider releases a model, it shows up in Studio's model menu without a yaaf update. If you already know its id, type it in.

To try a new model safely, run your [evals](evals.md) against it with `-target env:prod+model:<new model>`, then change the agent's model and publish.

Some models also need a newer version of their maker's SDK. yaaf checks for SDK releases six times a day and tests each one with real models before adopting it. If you host yaaf yourself, you can [update an SDK yourself](../../docs/self-hosting.md#new-models) without waiting for a yaaf release.

## Add a provider key

In Studio, open **Integrations → Model providers**. The key is stored encrypted, and agents never see it. You can also set `ANTHROPIC_API_KEY`, `OPENAI_API_KEY` or `GEMINI_API_KEY` on the control plane.

## Use your own endpoint

Set `providerBaseUrl` to send one agent's model calls somewhere else, such as a gateway or a server that hosts open models:

```json
{
  "runtime": {
    "harness": "pi",
    "model": "your-model",
    "providerBaseUrl": "https://models.example.com/v1"
  }
}
```

- When the URL differs from the one configured for the workspace, calls go out **without** the workspace's key.
- The address must be public. For a local server such as Ollama, either set the URL under **Model providers**, where operator settings aren't restricted, or start the control plane with `YAAF_ALLOW_PRIVATE_PROVIDER_URLS=1` on a development machine.

## Switch in the middle of a thread

Change the harness or model, publish, and send the next message on the same thread. yaaf notices the change and gives the new harness a handoff built from the thread's record. The thread's workspace files, the user's memory and their connected accounts stay where they are.

Anything private to the old harness, such as its cached context, doesn't carry over. If you switch back later, that harness gets a handoff too.

The stream reports a switch as a `handoff.applied` event with `fromHarness`, `toHarness` and `messageCount`.

To try another harness without publishing, use **Test → Compare harnesses** in Studio, or send an override with a developer key:

```bash
curl -X POST "$YAAF_URL/v1/threads/$THREAD_ID/messages" \
  -H "X-Yaaf-API-Key: $YAAF_API_KEY" -H "Content-Type: application/json" \
  -d '{"content": "Same question again", "harness": "openai-agents-sdk", "model": "gpt-6.2-sol"}'
```

## Limit a run

```json
{
  "policies": {
    "budgets": { "maxTurnsPerRun": 15, "sandboxTimeoutSec": 120 }
  }
}
```

These are the defaults. `sandboxTimeoutSec` is wall-clock time and includes time spent waiting for an approval, so raise it for agents that [ask a person first](tool-rules.mdx#approvals).
