# Send traces to OpenTelemetry

yaaf can send a trace of every run to your own OpenTelemetry collector, or to any tracing service that accepts OTLP over HTTP with JSON. Each workspace has its own endpoint and gets only its own runs.

## Set it up

You need to be an admin of the workspace.

1. In Studio, open **Developers → Trace export**.
2. Enter your endpoint. yaaf adds `/v1/traces` unless the address already ends in it.
3. Add the headers your service needs, such as `Authorization`. yaaf encrypts them and never shows their values again.
4. Save, then choose **Send test trace**. Look for a span named `yaaf test` in your service.

The endpoint has to be a public `https` address. If your collector is on a private network, put it behind a public address that checks a header.

yaaf sends JSON only. If your service accepts only gRPC or protobuf, run an [OpenTelemetry Collector](https://opentelemetry.io/docs/collector/) in front of it.

You can do the same with an admin API key:

```bash
curl -X PUT "$YAAF_URL/v1/trace-export" \
  -H "X-Yaaf-API-Key: $YAAF_API_KEY" -H "Content-Type: application/json" \
  -d '{"endpoint": "https://otel.example.com", "headers": {"Authorization": "Bearer ..."}}'

curl -X POST "$YAAF_URL/v1/trace-export/test" -H "X-Yaaf-API-Key: $YAAF_API_KEY"
```

## What a trace contains

yaaf sends one trace when a run finishes, whether it completed or failed. Its `service.name` is `yaaf`, and its spans follow the [GenAI semantic conventions](https://opentelemetry.io/docs/specs/semconv/gen-ai/).

| Span | What it covers | Attributes |
| --- | --- | --- |
| `invoke_agent <agent name>` | The whole run | `gen_ai.provider.name`, `gen_ai.request.model`, `gen_ai.agent.id`, `gen_ai.conversation.id` (the thread), `gen_ai.usage.input_tokens`, `gen_ai.usage.output_tokens`, `yaaf.run.id`, `yaaf.run.status`, `yaaf.run.eval` (true for runs started by an eval), `yaaf.harness`, `yaaf.agent.version`, `yaaf.tenant.id` (the workspace), `yaaf.end_user.id`, `yaaf.account.id` (their [customer account](customer-accounts.md)), `yaaf.cost_usd` |
| `execute_tool <tool>` | One tool call | `gen_ai.tool.name`, `gen_ai.tool.call.id` |
| `approval <tool>` | The wait for a person to approve a call | `gen_ai.tool.name`, `yaaf.approval.approved` |

Prompts, answers, tool arguments and tool results are never sent. A failed run's error message is. Turn on **Leave out user ids and error messages** to leave out the message, `yaaf.end_user.id` and `yaaf.account.id`.

## When traces don't arrive

**Developers → Trace export** shows how the latest delivery went, with the status your endpoint answered. yaaf tries again after 1, 5 and 30 seconds if the endpoint can't be reached or answers 408, 429 or a 5xx status. After that the trace is dropped, as are new traces while more than 128 are waiting for your endpoint. The run is still in Studio under **Runs & traces**.

If you run yaaf yourself, you can also send [every workspace's traces to one place](../../docs/self-hosting.md#observability).
