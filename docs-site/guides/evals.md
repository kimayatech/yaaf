# Evals

An eval sends the same test cases to several targets and compares the results. A target is a version or an environment, optionally with another harness or model. Use one to answer "is v4 better than what's in prod?" or "would a cheaper model do?"

## Write cases

```json
{
  "cases": [
    {
      "name": "refund policy",
      "input": "Can I get a refund after 40 days?",
      "expect": { "contains": ["30 days"], "notContains": ["yes"] }
    },
    {
      "name": "tone",
      "input": "This is broken!!",
      "expect": { "regex": "(?i)sorry|apolog", "maxLatencyMs": 20000 }
    }
  ]
}
```

| Check | Passes when |
| --- | --- |
| `contains` | The reply has every string. Case is ignored. |
| `notContains` | The reply has none of the strings. Case is ignored. |
| `regex` | The reply matches the pattern. |
| `maxLatencyMs` | The run finished in time. |

## Run it

In Studio, open **Evals** and choose the agent, cases and targets. From a terminal:

```bash
yaaf eval agt_... cases.json \
  -target env:prod \
  -target env:dev \
  -target env:dev+model:claude-haiku-5-5
```

The result shows pass rate, average and 95th percentile latency, tokens and estimated cost for each target.

![Eval results in Studio: pass rate, latency, tokens and cost for prod, dev, and dev on another harness.](../src/assets/eval-results.webp)

## Gate a release in CI

The command exits with an error when any target falls below `-min-pass`, which is 1.0 unless you set it:

```bash
yaaf push agent.json
yaaf eval agt_... cases.json -target env:dev -min-pass 0.9
yaaf promote agt_... -note "Passed evals in CI"
```

## How cases run

- Each case runs on its own thread with its own end-user id, so memory from one case can't affect another.
- Tool calls that need approval are denied, because nobody is there to answer. Other tools really run, so point the agent at test systems.
- An eval takes up to 100 cases and 4 targets, and a workspace can have three running at once.
- Runs count toward usage and the monthly budget.
