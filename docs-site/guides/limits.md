# Limits

The numbers yaaf enforces, what happens when one is reached, and which of them you can change.

## Limits you set

| Limit | Where | When it is reached |
| --- | --- | --- |
| Runs per minute and per day for each end user | `endUserLimits` on the workspace. See [Get started](../../docs/getting-started.md#6-work-from-the-terminal-or-your-backend). | 429 with `run_limit` and `Retry-After` |
| Runs per minute and per day, and a monthly budget, for each customer account | `accountLimits` on the workspace, or `limits` on one account. See [customer accounts](customer-accounts.md#limits). | 429 with `run_limit`, or 402 with `budget_reached`, and schedules fail |
| Monthly budget for the workspace | **Settings → Limits & budget** | 402 with `budget_reached`. Runs that a schedule starts are not stopped by it, unless they are long-running. Runs that a trigger starts are. |
| Model turns in one run | `policies.budgets.maxTurnsPerRun` in the [agent spec](../../docs/agent-spec.md). Default 15. | The run fails |
| Time for one run | `policies.budgets.sandboxTimeoutSec`. Default 120 seconds. | The run fails |
| Wait for an in-app action | `tools.appActions.timeoutSec`. Default 60 seconds, at most 600. | The agent is told the action failed |

In the errors, `scope` says whose limit it was: `user`, `account` or `workspace`. Budgets are estimated from list prices, so treat them as a guard rail and not as an invoice.

The time a run waits for an approval or for your page counts toward `sandboxTimeoutSec`. Set it higher on agents that ask people to confirm things. With [`runtime.longRunning`](../../docs/agent-spec.md), the defaults are 1000 turns and 8 hours, and waiting doesn't count.

## Fixed limits

| What | Limit |
| --- | --- |
| A file a user uploads to a thread | 5 MB |
| What an in-app action returns to the agent | 256 KB |
| One tool result from an MCP server | 16 MB |
| The tool list of one MCP server | 2 MB |
| One request to a model | 32 MB |
| A thread's files, when they are kept in Postgres | 100 MB compressed |
| Delegation between agents | 3 levels deep |
| An end user's session | 1 hour. The JavaScript SDK asks your backend for a new one before then. |
| A run started by a schedule | The schedule waits 30 minutes for it. After that the attempt counts as failed and is tried again, while the first run goes on. For scheduled work that takes longer, use [`runtime.longRunning`](../../docs/agent-spec.md). |
| A [sandbox environment](sandbox-environments.md) | 30 minutes for the setup, a 64 KB setup script, 100 packages and 200 allowed hosts. The result of the setup can be 2 GiB when compressed. |
| [Git repositories](git-repositories.md) of a thread | 10 |
| [Work](work.md) | 200 pieces of work that go on at the same time in a workspace. Each has 20 tasks at most, 5 of them at the same time, unless you change its `limits`. |
| [Triggers](triggers.mdx) | 200 in a workspace. Each starts at most 30 runs a minute, and 200 a day unless you change `runsPerDay`. An event can have 2 MB. |
| An eval | 100 cases, 4 targets, 10 minutes for each run |
| A webhook delivery | After a network error, a 5xx, a 408 or a 429 it is retried after 1, 5 and 30 seconds, then dropped. Any other 4xx drops it at once. |

## Limits of a shared server

These apply when several organizations share one yaaf, as on yaaf Cloud. Whoever runs the server sets them, and [self-hosting](../../docs/self-hosting.md#limits-for-each-organization) lists the defaults.

| What | When it is reached |
| --- | --- |
| Workspaces, members and connected clusters in an organization | The request is refused with `organization_limit` |
| Turns a workspace runs at once on the shared cluster | More turns wait, for up to 10 minutes. When 20 are waiting, new runs get a 429 with `Retry-After`. |
| One turn on the shared cluster | Stopped after 30 minutes, even if `sandboxTimeoutSec` is longer |
| Runs or minutes in a month | New runs get a 402 until the next month |
| Schedules in a workspace, and the shortest time between two runs of one | The schedule is refused. As many triggers are allowed as schedules. |

A cluster you connect yourself has no limit on turns at once or on a turn's length.

## Handle a limit in your app

- On a 429, wait for the number of seconds in `Retry-After` and try again. The JavaScript SDK keeps the message as failed with `retryAfter` set, so you can show when to retry.
- On a 402 with `budget_reached`, retrying won't help until the month ends or someone raises the budget. With `scope: account` the error names no amounts, so you can show its text to the account's users. For the other scopes, show text of your own based on `code`.
- Both arrive as an `error` with a `code` in the [JavaScript SDK](../../clients/js/README.md) and as the response body from the API.
