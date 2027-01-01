# Work with several agents

A piece of work has a lead agent, which can split it into tasks and give them to other agents. The tasks go on at the same time, each in its own thread and sandbox. yaaf keeps one record of all of it: the tasks, the runs, the results and the cost.

Use it for something that is too large for one run, or that has parts for different agents. For a short question to another agent, whose answer the agent needs right away, use [delegation](tools.md#other-agents).

## Start a piece of work

In Studio, open **Work** and choose **New work**. A [trigger](triggers.mdx#start-a-piece-of-work) can start work too, such as for a new label on an issue. Or use the API:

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

- `start_task` gives a task to an agent and returns at once. The agent sees only the prompt of the task, so the lead agent has to put everything into it that the other one needs to know. With `after`, the task [goes on from an earlier one](#work-in-repositories).
- `list_tasks` shows the tasks with their status and results.

It can give tasks to itself and to the agents in its [`tools.builtIn.delegateAgents`](../../docs/agent-spec.md). If its `policies.allowedTools` isn't empty, the two tools have to be in that list. In a repository, each task gets its own branch, so it opens at most one pull request. Agents that work on a task can't start others. In `prod`, all of them run their `prod` version, and an agent without one is left out.

The lead agent doesn't wait for the tasks. It ends its turn, and when all tasks have ended, it gets another one with their results. Then it starts more tasks, or says what the result is.

If the server restarts during a run, the agent is started again in the same thread, twice at most.

## Work in repositories

Agents work in the [repositories](git-repositories.md) of their own spec. `repositories` in the request replaces those for all agents of the work. An agent that one of them asks for help with `delegate_to_agent` gets the same repositories and branch, if its own spec has repositories.

To have an agent change what it did in an earlier task, the lead agent names that task in `after` when it starts the new one. The new task goes on in the earlier task's thread, with its files and on its branch, so the agent can push more commits to the same pull request. The earlier task has to be the same agent's and has to have ended.

Each other task gets its own branch in each repository, and its agent can push no other one. The name comes from the first pattern with a `*` in the branches that the agent may push: from `yaaf/*`, a task gets a branch such as `yaaf/3f9c2ab1-7d10e4b5`. If no pattern has a `*`, tasks share the branches that you named. The lead agent can push all branches that its repositories allow.

`branch` of a task shows its branch, and `pullRequests` of the work shows the pull requests that agents opened. Their `state` changes from `open` only if the GitHub App [sends its events](#fix-what-fails-on-github).

## Check the results

Give an agent checks, and yaaf runs them in its sandbox when it says that it is finished:

```json
{
  "policies": {
    "checks": [
      { "name": "Tests", "command": "npm ci && npm test", "timeoutSec": 900 },
      { "name": "Types", "command": "npx tsc --noEmit" }
    ]
  }
}
```

A check passes if its command exits with 0. If one fails, the agent gets its output and goes on in the same thread, three times at most. Then the task fails, and the lead agent hears about it. `limits.maxRounds` changes how often. The agent can't skip a check, but it can change the files that a check uses, such as the tests, so look at those in the pull request.

A check starts in the repository's folder if the agent has exactly one repository, or else in the workspace. `path` names another folder. It runs with the same tools and network access as the agent's shell, and its time counts toward the run's `sandboxTimeoutSec`.

The lead agent's own checks run when it ends a turn and no task is open. Checks only run for a piece of work, not when someone talks with the agent. They need the `docker`, `kubernetes` or `gke-gvisor` driver.

## Fix what fails on GitHub

yaaf can also send an agent back when the checks on its pull request fail, such as your GitHub Actions. This needs a [GitHub App](git-repositories.md) that [sends its events](triggers.mdx#events-from-github) to yaaf:

1. In the app's settings on GitHub, under **Permissions & events**, give it the repository permissions Checks (read) and Actions (read). Pull requests is already set if agents open them.
2. Tick the events **Check suite** and **Pull request**.
3. Accept the new permissions for the installation.

When checks of the newest commit fail, the agent that opened the pull request gets the names of the failed checks and the end of their GitHub Actions logs, and goes on in the same thread. Without Actions (read), it gets no logs. This happens `limits.maxRounds` times for each pull request. After that the task fails and the lead agent hears about it, or the work needs you if the lead agent opened the pull request itself.

Logs can contain text from anyone who can change the code or its dependencies, and the agent reads them. So protect the main branch, and give the agent only the tools that it needs.

Once all pull requests of the work are merged or closed and no agent is running, the work is `done`. If someone reopens one of them, the work is open again too.

## Follow it

Studio's **Work** page shows all of it on a board, from what needs you to what is closed. Open a card to see the tasks, what their checks said and the pull requests, and to write to the lead agent.

`GET /v1/work/{id}` shows where the work is. `GET /v1/work` lists all of it, and takes `status` and `agentId`.

| Status | Meaning |
| --- | --- |
| `working` | An agent is running. |
| `needs_you` | A tool call waits for approval, the lead agent failed, tasks failed and the lead agent started no others, its checks or those of its pull request still fail, or the cost limit is reached. `reason` says which. |
| `ready` | The lead agent has nothing left to do. `summary` is what it said last. |
| `done` | Someone marked it as done with `POST /v1/work/{id}/done`, or all its pull requests are merged or closed. |
| `cancelled` | Someone stopped it with `POST /v1/work/{id}/cancel`. |

`POST /v1/work/{id}/messages` with a `text` tells the lead agent something more. If it is working, it gets the message in its next turn. Otherwise it starts again, also when the work is `ready` or `done`. If the work needs you because of failed tasks, a message also tells yaaf that you have dealt with them.

## Limits

| Limit | Default | Most |
| --- | --- | --- |
| `maxTasks` | 20 | 100 |
| `maxParallel`, the tasks that go on at the same time | 5 | 20 |
| `maxRounds`, how often an agent goes on because its checks failed | 3 | 10 |
| `maxCostUsd` | None | |

Once the ended runs have cost `maxCostUsd`, no other run starts. Those that go on already aren't stopped, so the work can cost more than that. `PATCH /v1/work/{id}` with other `limits` lets it go on.

The runs also count toward the workspace's monthly budget, and they wait for their turn when the workspace has as many runs at a time as it may have.

Deleting the lead agent, or the user that the work is for, deletes the record too.
