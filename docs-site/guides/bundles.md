# Bundles

A bundle describes a whole setup in one JSON document: agents that hand work to each other, the tool servers they use, and their schedules, triggers and evals. Applying it to a workspace creates all of it in one call. Applying a newer version changes only what differs.

## Start from a template

yaaf comes with eight bundles to start from:

| Template | What it sets up |
| --- | --- |
| `support-assistant` | One agent that answers your users inside your product, keeps what they tell it and asks before it acts for them |
| `customer-support` | Four agents for your customers: a front desk that hands over to agents for orders, billing and bug reports. It asks for the address of your order system's tool server, and adds Stripe and Linear. Each call to the order server carries the customer's id in `X-Yaaf-End-User-Id` ([`sendIdentity`](customer-accounts.md)), and the server must answer for that customer only. Its lookups run without asking. Everything else waits for [your team](tool-rules.mdx#who-can-approve), not for the customer: a refund, a cancellation, a bug report, and every call to Stripe or Linear, which hold more than one customer's data. The team has 25 minutes to answer. After that the front desk tells the customer that nobody did, as long as it handed over in the first five minutes of its own 30. |
| `hr-ops` | Four agents for your employees: a policy desk that answers from your handbook and hands over to agents for leave, onboarding and letters. It asks for the address of your HR system's tool server and for the [knowledge collection](knowledge.md) that holds your handbook and letter templates. Each call to the HR server carries the employee's id in `X-Yaaf-End-User-Id` ([`sendIdentity`](customer-accounts.md)), and the server must answer an employee for their own record only, while your HR staff and the trigger below have to reach a new hire's record. Don't link its agents to Slack or Teams: an answer in a channel could show a balance or a letter to others, and yaaf doesn't stop you from linking them. Its `get`, `list` and `search` tools and the handbook run without asking. Everything else waits for [your team](tool-rules.mdx#who-can-approve), not for the employee: a leave request, a change to a record, a letter that goes out. A tool with `payroll` in its name is blocked. A [trigger](triggers.mdx) named `signed-offer` starts onboarding from a signed webhook with the fields `offer.name`, `offer.role`, `offer.startDate` and `offer.manager`. It is created switched off. A run that it starts only reads and ends with the checklist, because a call that waits for approval with nobody there would use up the run's time. Its runs send `trigger:` and the trigger's id in place of an employee's id, so your server can tell them apart. |
| `it-ops` | Four agents for your IT team: a help desk that answers from your guides and hands access requests to an access agent, an on-call agent and a weekly review. It asks for two tool servers of yours, one for the directory (accounts, groups, licences) and one for logs, dashboards and deploys, and for the [knowledge collection](knowledge.md) with your IT guides and access policy. Calls to the directory carry the id of the person who asked. In Slack that is `slack:` and the person's Slack user ID, so the server has to know those ids too. Tools named `get`, `list` or `search`, the monitoring server's `query` tools and the guides run without asking. Every other call waits for [your team](tool-rules.mdx#who-can-approve): new access, a rollback, a reset. `directory__delete_*` is blocked. The weekly review can only read, and its schedule is created switched off. Its runs send `scheduler:` and the schedule's id in place of a person's id, so the directory server has to answer that id for the whole directory. A [trigger](triggers.mdx) named `alert` starts the on-call agent from a signed webhook with the fields `alert.title`, `alert.service`, `alert.severity`, `alert.startedAt` and `alert.description`. It is created switched off too. A run that an alert starts only reads and ends with a write-up and what it recommends. Ask the agent in a conversation to make the change, and an admin approves it. |
| `field-ops` | Four agents for your crews and dispatchers: a job guide that answers technicians from your manuals and hands over to agents for parts and job reports, and a dispatcher agent that fits jobs to crews. It asks for the tool server of your job system, with jobs, crews and stock, and for the [knowledge collection](knowledge.md) with your manuals. Calls carry the id of the person who asked. In Slack that is `slack:` and the person's Slack user ID, so the server has to know those ids too. Tools named `find`, `get`, `list` or `search` and the manuals run without asking. Every other call waits for [your team](tool-rules.mdx#who-can-approve): a move, a parts order, a filed report. `jobs__cancel_*` is blocked. |
| `software-factory` | Five agents that take an issue to a pull request in one GitHub repository. See [The software factory template](#the-software-factory-template). |
| `ops-copilot` | One agent for a team's Slack channel, with GitHub and Linear. It reads without asking, and a person approves every other tool call. Tools named for deleting are blocked; a tool that deletes through one of its arguments asks for approval like any other change. |
| `scheduled-reporter` | One agent that writes a report from Linear on a schedule. It can only read. The schedule is created switched off. |

In Studio, open **Agents → New agent**, pick a template and answer its questions. Studio shows what it will create and which connections the workspace still needs, then sets it up. If the workspace has the template already, Studio sets up another one beside it, under a name of its own such as `scheduled-reporter-2`. To change the one you have instead, choose it in the list: the form starts from your earlier answers and from the harness and model its agent uses. A setup that stopped halfway is chosen for you, so that setting it up again finishes it. `GET /v1/bundle-templates` returns the same bundles as JSON, to apply with the API or to save and change.

The templates' agents name no harness or model. You choose them when you apply one.

## The software factory template

`software-factory` sets up five agents for one repository:

| Agent | Does | Starts on |
| --- | --- | --- |
| `planner` | Reads the issue and the code, posts a plan on the issue, and leads the [piece of work](work.md): it gives the plan to the coder and the pull request to the reviewer, three rounds at most. It reads files and has no shell | An issue gets the label you chose |
| `coder` | Writes the change on its own branch, runs your test command as a [check](work.md#check-the-results) and opens the pull request | A task from the planner |
| `reviewer` | Reviews the pull request against the plan and comments on it | A task from the planner |
| `triage` | Comments on a new issue: what kind it is, how urgent it looks, what is missing. It reads files and has no shell | An issue is opened |
| `release` | Writes a release note as a comment on the pull request | A pull request is merged |

Before you set it up, the workspace needs [Git access](git-repositories.md) with a GitHub App for the repository that may push `yaaf/*`, has pull requests turned on and [receives events](triggers.mdx#events-from-github). In the app's settings on GitHub, tick the events Issues and Pull requests, and set the repository permission **Issues** to **Read and write**: the planner and the triage agent comment on issues, which GitHub allows only with that permission. The template asks for the repository, the id of that Git access, your test command and the label. The setup is refused, with nothing created, if the Git access is missing or receives no events. The agents need a harness with a shell and an agent plane that can run [repositories](git-repositories.md#what-you-need).

What a person still does:

- **Approve each task.** The planner's `start_task` waits for [your team](tool-rules.mdx#who-can-approve): first the coder's task with the plan, then each review and each round of changes. The plan is on the issue and in the call. Reject it with a reason, and the planner changes the plan and asks again. To approve only the plan, change the rule in the planner's **Tool rules** after the setup. The planner's run lasts 30 minutes at most, so if nobody answers in that time the work shows as needing you. Send it a message on the **Work** page to go on.
- **Merge.** No agent has a tool that merges, and the template doesn't add one. Only the coder can push, and only its task's branch. When the reviewer asks for changes, the coder goes on in the same files and pushes to the same pull request.
- **Switch the triggers on.** All three are created switched off and use the agents' `dev` versions. Turn them on under each agent's **Deploy** tab when you have read the agents' instructions.

Each piece of work stops starting new runs once it has cost 25 US dollars, and has eight tasks at most. Change `work.limits` in the trigger to move that. In a public repository anyone can open an issue, so the triage agent reads text from strangers. It can read the repository's files and comment, and nothing else: its rules block the shell and every change to a file.

## Describe what you need

Studio's setup assistant writes a bundle for you. Open **Agents → New agent → Describe what you need**, choose the model it should use, and say what the agents are for. It asks what it needs to know, shows what it would create, and applies the bundle after you confirm. Before you confirm, Studio shows the address and sign-in of each new tool server, including the workspace secret it would be sent, when each schedule runs and whether it starts switched on, and whether each agent's tools wait for approval. If you stop the assistant, the question goes away and nothing is applied.

The assistant is an agent in your workspace, called Setup assistant. Its only tools are [in-app actions](tools.md#in-app-actions) that Studio runs in your browser, so it can do nothing your own role doesn't allow, and it can't run from Slack, a schedule or the API. It never takes keys or passwords; those go in under Integrations. It needs a real model, so add a model key first.

## Write a bundle

```json
{
  "name": "support-desk",
  "version": "1.0.0",
  "title": "Support desk",
  "questions": [
    { "key": "company", "prompt": "What is your company called?", "required": true },
    { "key": "tone", "prompt": "How should the agents sound?", "default": "friendly" }
  ],
  "toolServers": [
    { "name": "stripe", "gallery": "stripe" },
    { "name": "orders", "url": "https://tools.example.com/mcp", "auth": { "type": "workspace-secret", "secretRef": "orders-key" } }
  ],
  "agents": [
    {
      "name": "lead",
      "spec": {
        "metadata": { "name": "{{company}} support" },
        "instructions": { "system": "You answer customers of {{company}}. Be {{tone}}. Hand billing questions to the billing agent." },
        "runtime": { "harness": "claude-agent-sdk", "model": "claude-sonnet-4-6" }
      },
      "delegates": ["billing"],
      "toolServers": ["orders"]
    },
    {
      "name": "billing",
      "spec": {
        "metadata": { "name": "{{company}} billing" },
        "instructions": { "system": "You answer billing questions for {{company}}." },
        "runtime": { "harness": "claude-agent-sdk", "model": "claude-sonnet-4-6" }
      },
      "toolServers": ["stripe"]
    }
  ],
  "schedules": [
    { "name": "daily-summary", "agent": "lead", "cron": "0 9 * * *", "prompt": "Sum up yesterday's conversations for {{company}}." }
  ],
  "evals": [
    { "name": "refunds", "agent": "lead", "cases": [{ "name": "late refund", "input": "Can I get a refund after 40 days?" }] }
  ]
}
```

- `name` identifies the bundle in a workspace. Applying a bundle with the same name again updates what the first apply created.
- `questions` are asked before the bundle is applied. An answer replaces `{{key}}` everywhere in the bundle. A question with no answer uses its `default`; a `required` question with neither stops the apply.
- `toolServers` are added to the workspace's catalog. `gallery` names one of the [known servers](tools.md) by its key; otherwise give `url` and `auth`. A server the catalog already has under that name and address is used as it is. If the name is taken by a server at another address, the apply is refused.
- Each agent's `spec` is an ordinary [agent spec](../../docs/agent-spec.md). `toolServers` and `delegates` refer to the bundle's own tool servers and agents by name, so a spec in a bundle never contains ids.
- An agent's spec can leave out `runtime.harness` and `runtime.model`. Then whoever applies the bundle chooses them: `"runtime": { "harness": "…", "model": "…" }` beside `bundle` in the API call, or `-harness` and `-model` with `yaaf apply`. This lets one bundle work in workspaces with different model keys.
- `schedules` name their agent the same way. Set `"enabled": false` to create one switched off.
- `triggers` start an agent when an event arrives. See [Triggers in a bundle](#triggers-in-a-bundle).
- `evals` are saved with the bundle so the cases travel with it. Applying a bundle doesn't run them.

## Triggers in a bundle

A bundle can carry [triggers](triggers.mdx), which start one of its agents on a signed webhook or on events of a GitHub App:

```json
"triggers": [
  {
    "name": "new-ticket",
    "agent": "lead",
    "prompt": "A ticket came in for {{company}}: {{ticket.title}}",
    "conditions": [{ "field": "ticket.priority", "values": ["high"] }],
    "enabled": false
  },
  {
    "name": "labelled-issue",
    "agent": "lead",
    "source": "github",
    "github": { "gitAccessId": "{{git_access}}", "events": ["issues.labeled"], "checkout": true },
    "prompt": "Work on issue #{{issue.number}}: {{issue.title}}"
  }
]
```

- The fields are those of a trigger, with `agent` in place of `agentId`. That includes `work`, which has each event start a [piece of work](work.md).
- In `prompt`, `{{key}}` is an answer if the bundle asks that question. Any other `{{…}}` is a field of the event and is filled in when the event arrives.
- A new trigger uses the agent's `dev` version, because a bundle's agents land there. Change the trigger to `prod` after you publish the agent. Later applies leave that as it is, unless the bundle names an `environment` itself. If a new version gives the trigger another agent that has no version there, the step's `detail` says so.
- A GitHub trigger needs the id of a Git access in the workspace that receives events. Ask for it in a question, as above. The apply is refused before anything is created if the workspace has no such Git access.
- A webhook trigger gets its address when it is created. The apply doesn't return a signing secret: make one on the agent's Deploy tab, or with `POST /v1/triggers/{id}/secret`.

A new version of the bundle changes a trigger in place, so its address and secret stay. As with schedules, whether an existing trigger is switched on is the workspace's choice. A trigger can't change its source: give the changed one another name.

## Keep a bundle in a folder

A bundle of several agents is easier to read and review as a folder. [`yaaf apply`](cli.md) takes one:

```
support-desk/
  bundle.json
  agents/
    lead.json
    lead.md
    billing.json
  evals/
    refunds.json
```

In `bundle.json`, an agent can name files instead of holding its spec:

```json
{ "name": "lead", "file": "agents/lead.json", "instructionsFile": "agents/lead.md", "delegates": ["billing"] }
```

`file` is an agent spec. `instructionsFile` is a text file that becomes the agent's system instructions, and replaces the ones in the spec if it has any. An eval can name a `file` with its cases, in the format [`yaaf eval`](evals.md) takes. `{{key}}` works in these files too.

The command reads these files from the bundle's own folder only. A path that leads outside it, directly or through a link, is refused.

## Apply it

```bash
yaaf apply ./support-desk -answer company=Acme
```

The command lists what it would change, asks, and then applies. With the API, send the bundle as one JSON document:

```bash
curl -X POST "$YAAF_URL/v1/bundles/apply" \
  -H "X-Yaaf-API-Key: $YAAF_API_KEY" -H "Content-Type: application/json" \
  -d '{ "bundle": { ... }, "answers": { "company": "Acme" } }'
```

The answer lists each part and what happened to it:

```json
{
  "name": "support-desk",
  "version": "1.0.0",
  "applied": true,
  "steps": [
    { "kind": "toolServer", "name": "stripe", "action": "create", "id": "mcp_…" },
    { "kind": "agent", "name": "lead", "action": "create", "id": "agt_…" },
    { "kind": "schedule", "name": "daily-summary", "action": "create", "id": "sch_…" }
  ],
  "needs": [
    { "kind": "secret", "name": "stripe-api-key", "toolServer": "stripe" }
  ]
}
```

`needs` lists what the workspace still has to set up before the agents can use a tool server: a `secret`, an `oauthApp`, or a connected `account`. An admin adds these in Studio under Integrations. The bundle never carries a secret.

Everything is created in dev. Publishing an agent to prod stays a separate step.

Applying needs the developer role. Adding a tool server to the catalog, or letting an agent use one, needs the admin role, so the first apply of a bundle with tool servers has to come from an admin. The request is refused before anything is created if the caller's role doesn't cover it, or if one of its agents, schedules, triggers or new tool servers isn't valid.

## See what an apply would change

Send `"dryRun": true` to get the same answer without changing anything:

```json
{ "bundle": { ... }, "answers": { "company": "Acme" }, "dryRun": true }
```

`yaaf apply ./support-desk -dry-run` does the same from the command line.

When the workspace has an earlier version of the bundle, `previous` holds that version and each step's `action` is `create`, `update` or `unchanged`. An agent is updated when the spec the bundle asks for differs from the one the bundle last wrote. The update is a new version of the agent in dev, and the step's `changes` names the fields that differ:

```
support-desk 1.1.0, now at 1.0.0
  unchanged  tool server  stripe
  update     agent        lead  (instructions.system, runtime.model)
  unchanged  agent        billing
  unchanged  schedule     daily-summary
```

Two more kinds of step can appear. `access` lets an agent use one of the bundle's tool servers, and `evals` are the eval cases kept with the bundle.

A changed schedule replaces the old one, which doesn't count against the workspace's number of schedules. Whether an existing schedule runs is the workspace's choice: a new version of the bundle that changes `enabled` leaves it as it is, and the step's `detail` says so. A step that creates or updates something also has `facts`, read from the bundle with its answers and defaults filled in: a tool server's address and sign-in, a schedule's time, and an agent's default tool action. Show them to whoever confirms the apply.

If someone changed an agent after the bundle wrote it, the step's `detail` says so. The bundle's version goes on top, and the hand-made changes stay in the agent's version history.

Removing an agent, a schedule or a trigger from a bundle doesn't delete it from the workspace. Delete it yourself if you no longer want it.

## List applied bundles

`GET /v1/bundles` returns the bundles the workspace has applied, each with its version, the answers it was applied with and the ids of the agents, schedules and triggers it created. If an apply stopped halfway, the record has `"incomplete": true`. Its `version` is still the last one that finished, or empty if none has, and `attempted` is the version that apply was writing. Apply again to finish: the next apply goes on from what the stopped one made, and `yaaf apply` reuses the answers of the stopped one.

An apply saves its record before it makes anything and after each part it makes. If the record can't be saved at the start, the apply answers 503 and makes nothing. If it can't be saved later, the apply answers 500. When everything it made is already on record, the error says to apply again. Otherwise the error and the answer's `made` field name the agents, schedules and triggers that exist but aren't on record.

## Limits

A bundle holds at most 20 agents, 20 questions, and 50 each of tool servers, schedules, triggers and evals.
