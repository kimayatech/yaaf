# Getting started

In about five minutes you can go from nothing to an agent answering inside your own app. You don't need a model key to start.

## 1. Open yaaf Cloud or run yaaf

**yaaf Cloud.** Sign in with Google at [app.yaaf.ai](https://app.yaaf.ai). The control plane and Studio run there, so there is nothing to install. Go on to [step 2](#2-create-an-agent-and-get-a-first-reply).

To host yaaf yourself, pick one of these.

**Container (recommended).** One image holds the control plane, Studio and every harness worker:

```bash
docker run --rm -p 127.0.0.1:8080:8080 -v yaaf-data:/data ghcr.io/kimayatech/yaaf-controlplane:0.2.0-alpha.4
```

With Postgres, use the compose file: `docker compose -f deploy/docker-compose.yml up --build`.

**Binaries.** Download `yaaf_<version>_<os>_<arch>.tar.gz` from the [releases page](https://github.com/kimayatech/yaaf/releases). The binaries run the control plane; to run agents on the embedded agent plane you also need the workers from a source checkout (`npm install && npm run build && make antigravity`), then `yaaf dev` from that checkout.

**From source.**

```bash
git clone https://github.com/kimayatech/yaaf && cd yaaf
npm install && make build   # Gemini also needs Python 3.10 or later
./bin/yaaf dev
```

Open Studio at http://127.0.0.1:8080. Locally, with authentication off, everyone is an admin.

## 2. Create an agent and get a first reply

1. On **Home**, the *Get started* card walks you through setup: name your workspace, choose where agents run, connect a model, then create an agent. The first two take one click each: keep the starting name and use the built-in cluster. You can change both later under **Settings**.
2. Click **New agent**. With no model key saved yet, the agent starts on the **Demo** harness: it replies with scripted text so you can try threads, traces and the embedded chat first. Only the name is required: once it has one, **Create agent** is available on every step from Basics on, and the MCP servers step can add a server that needs no sign-in.
3. Open the agent's **Test** tab and send a message. You'll see the reply stream in, with a trace of every tool call.

![The New agent page in Studio: start from a blank agent, a support assistant or a GitHub agent.](../docs-site/src/assets/new-agent.webp)

## 3. Connect a model

Add a key under **Integrations → Model providers** (stored encrypted in the vault). If you host yaaf yourself, you can also set `ANTHROPIC_API_KEY`, `OPENAI_API_KEY` or `GEMINI_API_KEY` on the control plane, or point the **Pi** harness at a local OpenAI-compatible endpoint such as Ollama.

If your agents run on [your own cluster](self-hosting.md#byoc-clusters), set the keys there instead: it never receives keys saved in Studio.

Then change the agent's harness and model on the **Build** tab and publish. The same thread keeps working across harnesses.

| Harness | Provider | Example models |
| --- | --- | --- |
| `claude-agent-sdk` | Anthropic | `claude-sonnet-5-5`, `claude-opus-5-5`, `claude-haiku-5-5` |
| `openai-agents-sdk` | OpenAI | `gpt-6.2-sol`, `gpt-6.3-astra` |
| `antigravity-sdk` | Google Gemini | `gemini-4-neon`, `gemini-4-carbon` |
| `google-adk` | Google Gemini (OpenAI-compatible API) | `gemini-3.8-flash`, `gemini-3.1-pro-preview` |
| `pi` | Any OpenAI-compatible endpoint | whatever your endpoint serves |
| `demo` | none | `demo` |

Use `antigravity-sdk` for Gemini: it runs Google's Antigravity SDK. `google-adk` runs yaaf's own agent loop. See [Google harnesses](self-hosting.md#google-harnesses).

`GET /v1/models` returns the same list, with whether each harness is ready to run.

## 4. Promote it to prod

New agents are deployed to **dev** only. On the **Deploy** tab, promote a version to **prod** (admins only, with a release note). End users and Slack/Teams channels always run the prod version; you keep testing the latest version in Studio.

![The Deploy tab: a newer version on dev, an older one on prod, and a button to promote.](../docs-site/src/assets/studio-deploy.webp)

## 5. Embed it in your app

Your server mints a short-lived end-user token with an API key; your frontend renders `<YaafChat>` with it:

```bash
npm install @yaaf-ai/react@next
```

The [`@yaaf-ai/react` README](../ui-kit/README.md) shows both halves, and [`examples/embed-quickstart`](../examples/embed-quickstart) is a runnable app. Without React, or for an interface of your own, use the [JavaScript SDK](../clients/js/README.md).

## 6. Work from the terminal or your backend

The `yaaf` CLI keeps agents in files you can review and version:

```bash
yaaf init support-bot              # writes agent.json (demo harness; -harness claude-agent-sdk etc.)
yaaf push agent.json               # creates the agent, then publishes new versions to dev
yaaf chat agt_... "hello"          # streams the reply; omit the message for an interactive chat
yaaf promote agt_...               # points prod at the dev version
yaaf logs agt_...                  # recent runs with status, tokens and cost
```

It talks to a local control plane by default. For another one, run `yaaf login <url>`, or `yaaf login` for yaaf Cloud.

From backend code, use the API ([OpenAPI spec](openapi.yaml)), [`@yaaf-ai/client/server`](../clients/js/README.md) in TypeScript, or the [Python client](../clients/python). For work that should finish without a user watching, start a run with `POST /v1/agents/{id}/runs` and subscribe a [webhook](events.md#webhooks) to `run.completed` and `approval.required` instead of polling.

To keep one user from running up your model bill, set per-user limits on the workspace:

```bash
curl -X PUT $YAAF_URL/v1/workspace -H "X-Yaaf-API-Key: $YAAF_API_KEY" -H "Content-Type: application/json" \
  -d '{"endUserLimits": {"runsPerMinute": 10, "runsPerDay": 200}}'
```

Requests over a limit get a 429 with `Retry-After`. Limits on the operator workspace apply to all tenants; add `-H "X-Yaaf-Workspace: <tenant>"` to set one tenant's own. Each control-plane replica counts on its own.

## 7. Compare before you promote

An eval runs a test set against versions, environments, harnesses or models and compares pass rate, latency, tokens and cost:

```json
{"cases": [
  {"name": "refund policy", "input": "Can I get a refund after 40 days?", "expect": {"contains": ["30 days"], "notContains": ["yes"]}},
  {"name": "tone", "input": "This is broken!!", "expect": {"regex": "(?i)sorry|apolog", "maxLatencyMs": 20000}}
]}
```

```bash
yaaf eval agt_... cases.json -target env:prod -target env:dev -target env:dev+model:claude-haiku-5-5 -min-pass 0.9
```

Checks are `contains` and `notContains` (case-insensitive), `regex` and `maxLatencyMs`. The command exits non-zero when a target falls below `-min-pass`, so it can gate a CI job. The API is `POST /v1/evals` and `GET /v1/evals/{id}`.

Each case runs on its own thread and end-user identity, so memory from one case can't leak into another, and tool calls that need approval are denied rather than paging an approver. Up to three evals can run at once per workspace.

## Next

- [Connect an agent to your product's API](../docs-site/guides/your-api.mdx): a tutorial with a starter app, where the agent works on each signed-in user's own data.
- [Agent spec reference](agent-spec.md): every field of an agent.
- [API reference](openapi.yaml) and [events and webhooks](events.md).
- [Self-hosting](self-hosting.md): authentication, secrets, Postgres, BYOC clusters and Kubernetes.
- [Architecture](architecture.md): how the control plane, agent plane and harness workers fit together.
