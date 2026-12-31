# Work with several agents

A piece of work has a lead agent, which can split it into tasks and give them to other agents. The tasks go on at the same time, each in its own thread and sandbox. yaaf keeps one record of all of it: the tasks, the runs, the results and the cost.

Use it for something that is too large for one run, or that has parts for different agents. For a short question to another agent, whose answer the agent needs right away, use [delegation](tools.md#other-agents).

## Start a piece of work

```bash
curl -X POST "$YAAF_URL/v1/work" \
  -H "X-Yaaf-API-Key: $YAAF_API_KEY" -H "Content-Type: application/json" \
  -d '{
    "agentId": "agt_lead",
    "prompt": "Add an export to CSV, Excel and PDF to the orders page.",
    "environment": "prod",
    "limits": { "maxParallel": 3, "maxCostUsd": 20 }
  }'
```

The answer has the `id` of the work. This needs a developer or admin key.

## What the lead agent does

In such a run, the lead agent has two more tools:

- `start_task` gives a task to an agent and returns at once. The agent sees only the prompt of the task, so the lead agent has to put everything into it that the other one needs to know.
- `list_tasks` shows the tasks with their status and results.

It can give tasks to itself and to the agents in its [`tools.builtIn.delegateAgents`](../../docs/agent-spec.md). If its `policies.allowedTools` isn't empty, the two tools have to be in that list. Agents that work on a task can't start others. In `prod`, all of them run their `prod` version, and an agent without one is left out.

The lead agent doesn't wait for the tasks. It ends its turn, and when all tasks have ended, it gets another one with their results. Then it starts more tasks, or says what the result is.

If the server restarts during a run, the agent is started again in the same thread, twice at most.

## Follow it

`GET /v1/work/{id}` shows where the work is. `GET /v1/work` lists all of it, and takes `status` and `agentId`.

| Status | Meaning |
| --- | --- |
| `working` | An agent is running. |
| `needs_you` | A tool call waits for approval, the lead agent failed, tasks failed and the lead agent started no others, or the cost limit is reached. `reason` says which. |
| `ready` | The lead agent has nothing left to do. `summary` is what it said last. |
| `done` | Someone marked it as done with `POST /v1/work/{id}/done`. |
| `cancelled` | Someone stopped it with `POST /v1/work/{id}/cancel`. |

`POST /v1/work/{id}/messages` with a `text` tells the lead agent something more. If it is working, it gets the message in its next turn. Otherwise it starts again, also when the work is `ready` or `done`.

## Limits

| Limit | Default | Most |
| --- | --- | --- |
| `maxTasks` | 20 | 100 |
| `maxParallel`, the tasks that go on at the same time | 5 | 20 |
| `maxCostUsd` | None | |

Once the ended runs have cost `maxCostUsd`, no other run starts. Those that go on already aren't stopped, so the work can cost more than that. `PATCH /v1/work/{id}` with other `limits` lets it go on.

The runs also count toward the workspace's monthly budget, and they wait for their turn when the workspace has as many runs at a time as it may have.

Deleting the lead agent, or the user that the work is for, deletes the record too.
