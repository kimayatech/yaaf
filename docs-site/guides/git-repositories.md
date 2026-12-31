# Git repositories

An agent can work in your Git repositories. yaaf clones them into the agent's workspace before its first turn, and the agent changes files, runs your tests, commits and pushes a branch with ordinary Git commands. The credential for your Git host stays out of the sandbox.

## What you need

- The `claude-agent-sdk` harness, with the shell turned on under **Tools**.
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

1. On GitHub, open your organization's **Settings**, **Developer settings**, **GitHub Apps**, and create an app. Turn the webhook off, because yaaf doesn't use it.
2. Under **Repository permissions**, set **Contents** to **Read and write**. yaaf's tokens never include the **Workflows** permission, so GitHub refuses pushes that change files in `.github/workflows`.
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

The [agent spec](../../docs/agent-spec.md) lists all settings. With `push` you can narrow the branches further, for example to `yaaf/docs-*`. An empty list means none, like `readOnly`. Naming a branch that the Git access doesn't allow is an error.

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

A push to a branch that isn't allowed is refused, and Git tells the agent which ones are. If one push changes several branches, all of them have to be allowed. Tags are always refused.

Commits have the agent's name as their author, and the email address `agent@yaaf.invalid`.

The run's trace shows each [checkout and push](../../docs/events.md) with its branch and commit, and each push that yaaf refused.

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
