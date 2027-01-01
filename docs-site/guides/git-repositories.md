# Git repositories

An agent can work in your Git repositories. yaaf clones them into the agent's workspace before its first turn, and the agent changes files, runs your tests, commits and pushes a branch with ordinary Git commands. On GitHub it can open the pull request too. The credential for your Git host stays out of the sandbox.

## What you need

- Any harness except `demo`, with the shell turned on under **Tools**.
- An agent plane on the `docker`, `kubernetes` or `gke-gvisor` [driver](../../docs/self-hosting.md#runtime-drivers). Runs on other drivers fail with a message that says so.
- If your workspace is on someone else's yaaf server, a cluster of your own. Agents with repositories don't run on the shared cluster.
- Git 2.31 or later in the sandbox. yaaf's own images have it. If the agent uses a [sandbox environment](sandbox-environments.md) with another image, that image needs Git.

## Give agents access

Public repositories can be cloned without any setup. For private ones, and to let agents push, an admin adds Git access in Studio under **Integrations**, **Git access**. There are two kinds:

| Kind | Works with | What yaaf uses |
| --- | --- | --- |
| GitHub App | github.com and GitHub Enterprise | A token that yaaf makes for one repository. It ends after an hour, and can only read if the agent may not push. |
| Access token | Any Git host over HTTPS | The token as you entered it |

Each entry names its repositories and the branches that agents may push:

- `github.com/acme/shop` is one repository, and `github.com/acme/*` is every repository of acme. If several entries fit, yaaf uses the one that names the repository most exactly.
- Agents may push `yaaf/*` unless you change it. Leave the branches empty to let agents only read.

Use the test button in the list to check an entry on one of its repositories.

### Set up a GitHub App

1. On GitHub, open your organization's **Settings**, **Developer settings**, **GitHub Apps**, and create an app. Turn the webhook off, unless [events from GitHub](triggers.mdx#events-from-github) should start agents.
2. Under **Repository permissions**, set **Contents** to **Read and write**, and also **Pull requests** if agents should [open them](#pull-requests). With **Checks** and **Commit statuses** set to **Read-only**, agents can see how the tests of a pull request went. yaaf's tokens never include the **Workflows** permission, so GitHub refuses pushes that change files in `.github/workflows`.
3. Create a private key. GitHub downloads it as a `.pem` file.
4. Install the app on the repositories that agents work in.
5. In Studio, add Git access with the app's ID, the contents of the `.pem` file, and the repositories.

### With the API

```bash
curl -X POST "$YAAF_URL/v1/git-access" \
  -H "X-Yaaf-API-Key: $YAAF_API_KEY" -H "Content-Type: application/json" \
  -d '{
    "kind": "token",
    "repositories": ["gitlab.com/acme/*"],
    "push": ["yaaf/*"],
    "token": "'"$GIT_TOKEN"'"
  }'
```

This needs an admin key. The API never returns the credential.

## Add repositories to an agent

In Studio, add them to the agent's **Harness & model** settings. In the spec:

```json
{
  "runtime": {
    "harness": "claude-agent-sdk",
    "model": "claude-sonnet-5-5",
    "repositories": [
      { "url": "https://github.com/acme/shop" },
      { "url": "https://github.com/acme/handbook", "branch": "next", "depth": 1, "readOnly": true }
    ]
  }
}
```

The [agent spec](../../docs/agent-spec.md) lists all settings. With `push` you can narrow the branches further, for example to `yaaf/docs-*`. An empty list means none, like `readOnly`. An agent with `"readOnly": true, "pullRequests": true` can't push and still gets the [tools for pull requests](#pull-requests), for example to review. Naming a branch that the Git access doesn't allow is an error.

To choose the repositories for each task, send them when you start a thread or a run with a developer key. They take the place of the agent's:

```bash
curl -X POST "$YAAF_URL/v1/agents/$AGENT_ID/runs" \
  -H "X-Yaaf-API-Key: $YAAF_API_KEY" -H "Content-Type: application/json" \
  -d '{
    "prompt": "The checkout test fails on main. Find out why, fix it and push a branch.",
    "repositories": [{ "url": "https://github.com/acme/shop" }]
  }'
```

End users can't choose repositories.

## What the agent sees

Each repository is a folder in the workspace, with its name unless you set `path`. The agent's instructions list the repositories and the branches it may push. Later turns of the thread find the folder as the agent left it, with changes it hasn't committed. yaaf doesn't pull new commits by itself, but the agent can.

yaaf adds the repository's `AGENTS.md` and `CLAUDE.md` to the agent's instructions, whichever harness it uses. It takes the files in the repository's main folder, up to 32 KB each, as they are when a turn starts. The agent also gets the names of those in other folders, to read before it works there. Where they contradict your own instructions, the agent is told to follow yours.

Only the text of these two files counts. Settings, hooks, tool servers and permissions in a repository, such as those in `.claude` or `.mcp.json`, have no effect on the agent. Still, whoever can change `AGENTS.md` can tell the agent what to do, as with any other text it reads. Use [tool rules](tool-rules.mdx) for what it must not do.

A push to a branch that isn't allowed is refused, and Git tells the agent which ones are. If one push changes several branches, all of them have to be allowed. Tags are always refused.

Commits have the agent's name as their author, and the email address `agent@yaaf.invalid`.

The run's trace shows each [checkout and push](../../docs/events.md) with its branch and commit, and each push that yaaf refused.

## Pull requests

Turn on **Let agents open pull requests** in the Git access, or set `pullRequests` in the API. Agents then get these tools from [GitHub's tool server](https://github.com/github/github-mcp-server) for the repositories of that entry:

| Tool | What it does |
| --- | --- |
| `github__create_pull_request` | Opens a pull request for a branch that the agent pushed |
| `github__update_pull_request` | Changes its title, description, base branch or reviewers, or closes it |
| `github__list_pull_requests`, `github__pull_request_read` | Read pull requests, with their changes, reviews and checks |
| `github__add_issue_comment`, `github__add_reply_to_pull_request_comment` | Comment, and answer review comments |

None of them merges or approves a pull request, or writes to a branch. With a GitHub App, yaaf uses a separate token for these tools that can't push. GitHub takes a comment on an issue that isn't a pull request only if the app has the repository permission **Issues** set to **Read and write**. yaaf's token includes it when the app has it. The tools only work on the run's repositories.

Your [tool rules](tool-rules.mdx) apply. For example, a rule that asks for approval of `github:create_pull_request` lets a person look first. The run's trace has the address of each pull request that the agent opened, in the event [`repository.pull_request_opened`](../../docs/events.md).

An agent that has a tool server of its own named `github` gets that one's tools, not these. If an agent's repository is set to read only, it has no pull request tools there, unless the repository also sets `pullRequests`. A run can't use these tools for two repositories with the same owner and name on different hosts.

For a GitHub Enterprise Server, run GitHub's tool server yourself and [give the agent plane its address](../../docs/self-hosting.md#git-repositories).

## How the credential stays out of the sandbox

Git in the sandbox sends its requests to a proxy on the agent plane, which adds the credential and passes them on. The sandbox has a token for that proxy. It works for the run's repositories only, and ends with the sandbox. In a [sandbox environment](sandbox-environments.md) with limited network access, you don't need to allow the Git host.

An agent plane on a connected cluster asks yaaf for the credential when it needs one. It only gets it for the repositories of a run that it's working on.

If you delete a Git access entry, runs in progress lose it within an hour. Changes to its branches apply from the next run.

## Limits

- 10 repositories per thread.
- A thread's files, including its repositories, count toward the [limit for workspace files](limits.md). For a large repository, set `depth`, or keep files in a bucket or on [thread volumes](../../docs/self-hosting.md#thread-volumes-on-kubernetes).
- Git LFS, signed pushes, push options, and submodules that aren't in the agent's list don't work.
- Git in the sandbox can't reach another repository on the same host whose address goes on where one of the run's ends with a letter or digit, such as `acme/shop2` next to `acme/shop`. Add it to the agent's list to use it. Names such as `acme/shop-api` work.
- Repositories need an HTTPS address. SSH isn't supported.
