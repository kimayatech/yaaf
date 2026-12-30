# Customer accounts

If you sell to companies or teams, tell yaaf which one each user belongs to. Each customer account then has its own conversations, memory, limits and usage, and you can delete one without touching the others.

## Name the account

Pass `accountId` when your server creates the user's token:

```bash
curl -X POST "$YAAF_URL/v1/auth/end-user-token" \
  -H "X-Yaaf-API-Key: $YAAF_API_KEY" -H "Content-Type: application/json" \
  -d '{"endUserId": "ann", "accountId": "globex", "agentIds": ["agt_..."]}'
```

The [JavaScript SDK](../../clients/js/README.md) takes it in `createSession`, and the [Python client](../../clients/python/README.md) as `account_id`. When your backend starts a run or a thread for a user, or sets up a schedule, send `accountId` next to `endUserId` there too.

Use your own stable id for the customer: up to 128 letters, digits, dots, dashes and underscores, starting with a letter or digit. Like the user id, take it from your own session and never from the request body. You don't create accounts first. yaaf records one the first time you name it, and it shows up in Studio under **Customer accounts**, where you can give it a readable name.

## What is kept apart

A user is identified by both ids. `ann` in `globex` and `ann` in `initech` are two people who share no conversations, files, memories or connected accounts, and neither can open the other's threads. Agents, their tools and the workspace's secrets are shared by all your customers.

`ann` without an account is a third person. If your users already have conversations and you start to send `accountId`, they start with an empty list, and what they had stays with the user without an account.

## Limits

Set the default for every account under **Settings**, on the **Limits & budget** tab, or with the API:

```bash
curl -X PUT "$YAAF_URL/v1/workspace" \
  -H "X-Yaaf-API-Key: $YAAF_API_KEY" -H "Content-Type: application/json" \
  -d '{"accountLimits": {"runsPerMinute": 30, "runsPerDay": 1000, "monthlyBudgetUsd": 100}}'
```

One account can have its own. A limit you leave out comes from the workspace, and `0` means no limit:

```bash
curl -X PUT "$YAAF_URL/v1/accounts/globex" \
  -H "X-Yaaf-API-Key: $YAAF_API_KEY" -H "Content-Type: application/json" \
  -d '{"name": "Globex Corporation", "limits": {"runsPerDay": 5000}}'
```

| Limit | What counts | When it is reached |
| --- | --- | --- |
| `runsPerMinute`, `runsPerDay` | Runs that the account's users start, and runs your backend starts for them. Schedules and calls between agents don't count. Days are in UTC. | 429 with `run_limit` and `Retry-After` |
| `monthlyBudgetUsd` | Estimated model spend of all the account's runs in the calendar month, UTC | 402 with `budget_reached`, and schedules fail |

In both errors, `scope` is `account`. It is `user` when one user reached their own limit, and `workspace` when the budget of the whole workspace is spent. The budget error names no amounts, so you can show it to the account's users.

Runs are counted from the moment a limit is set. Spend is estimated from list prices. For a model without a known price, yaaf uses the price of similar models.

## Usage

An account's page in Studio shows its runs, tokens and estimated cost this month, with its threads and traces. **Usage & cost** can group by account and export a CSV.

With the API, `GET /v1/accounts` lists all accounts with this month's usage. `GET /v1/metering/timeseries?groupBy=account&bucket=day` returns the usage of each account per day, and `accountId=globex` narrows that, `/v1/threads` and `/v1/runs` to one account.

## Tell your tool servers who is asking

An agent that calls your own MCP server usually needs answers for one customer only. Turn on `sendIdentity` for the server, and every request of a run to it says who the run is for:

```json
{
  "auth": { "type": "workspace-secret", "secretRef": "crm-key", "sendIdentity": true }
}
```

| Header | Value |
| --- | --- |
| `X-Yaaf-End-User-Id` | The user's `endUserId`, percent-encoded |
| `X-Yaaf-Account-Id` | Their `accountId`. Missing for a user without an account. |

In Studio it is a switch on the server's authentication step. It needs `workspace-secret`, because the secret in `Authorization` is how your server knows that the request comes from yaaf. Check the secret first, then use the headers to decide what to return. The model can't see or change them.

**Test connection** in Studio runs for no user, so it sends the secret without these headers. Your server should still answer `initialize` and `tools/list` then.

## Delete a customer or a user

```bash
# One user of an account
curl -X DELETE "$YAAF_URL/v1/users/ann?accountId=globex" -H "X-Yaaf-API-Key: $YAAF_API_KEY"

# The account, with everything of its users
curl -X DELETE "$YAAF_URL/v1/accounts/globex" -H "X-Yaaf-API-Key: $YAAF_API_KEY"
```

Leave out `accountId` for a user without an account. Deleting a user needs the `developer` role, and deleting an account needs `admin`. Both are also on the account's page in Studio.

Turns that are under way stop. Then yaaf deletes conversations with their files and runs, memories, connected accounts, queued jobs and schedules. Tokens issued before stop working. If you create a new token for the same user later, they start from nothing.

A 503 means that some data is left. yaaf goes on by itself, and the audit log has an `account.deleted` or `end_user.deleted` entry when it's done. Sending the request again also deletes anything created since.

These stay:

- usage records, which name the account and not the user
- the audit log. It records the deletion with the id of the user or account. Older entries keep the ids of the people who acted, and the tool arguments in entries about blocked calls, policy warnings and edited approvals.
- what yaaf doesn't hold: database backups, traces and logs you export, webhook events already delivered, and files on clusters connected with a token

## If you host yaaf yourself

Upgrade every control-plane replica before you send `accountId`. An older replica ignores it and treats the user as one without an account.

[Connected clusters](../../docs/self-hosting.md#byoc-clusters) need the new version too. On an older one, runs for an account's users fail with a message that says to upgrade it, and `sendIdentity` sends nothing.
