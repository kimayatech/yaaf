# Knowledge

Agents can search documents that you give them, such as a help center, contracts or notes about a codebase. You choose the documents for each agent, and you can limit them to one customer account or to work in one repository.

A **collection** is a group of documents that agents can search. It has one or more **sources**, and a source has documents.

## Add documents

In Studio, open **Knowledge**, create a collection, add a source to it and upload your files. You can also drop files on a source. This needs the developer or admin role.

With the API:

```bash
curl -X POST "$YAAF_URL/v1/knowledge" \
  -H "X-Yaaf-API-Key: $YAAF_API_KEY" -H "Content-Type: application/json" \
  -d '{"name": "Help center", "description": "Shipping, returns and payments"}'

curl -X POST "$YAAF_URL/v1/knowledge/$COLLECTION/sources" \
  -H "X-Yaaf-API-Key: $YAAF_API_KEY" -H "Content-Type: application/json" \
  -d '{"name": "Articles"}'

curl -X PUT "$YAAF_URL/v1/knowledge/$COLLECTION/sources/$SOURCE/documents?name=returns.md&url=https://help.example.com/returns" \
  -H "X-Yaaf-API-Key: $YAAF_API_KEY" -H "Content-Type: text/markdown" \
  --data-binary @returns.md
```

yaaf reads Markdown, HTML and other text files in UTF-8, such as CSV and JSON. `name` identifies the document in its source, so an upload with the same name replaces it. `url` is optional. The agent gets it with each passage, so it can link to the page. `title` is optional too, and defaults to the first heading.

## Let an agent search

Add the collections on the agent's Build tab in Studio, under **Knowledge**, or name them in its spec:

```json
{ "tools": { "builtIn": { "knowledge": ["kn_..."] } } }
```

The agent then has two more tools:

- `search_knowledge` returns up to eight passages that fit a question, with the headings above them.
- `read_document` returns a whole document, 20,000 characters at a time.

The agent sees the name and the description of each collection, so say in the description what is in it. If the agent answers from memory instead of searching, tell it in its instructions to search first. If its `policies.allowedTools` isn't empty, the two tools have to be in that list.

## Limit who sees a source

| Set on the source | Which runs see it |
| --- | --- |
| Nothing | All runs of agents that have the collection |
| `accountId` | Only runs for users of this [customer account](customer-accounts.md) |
| `repository`, such as `github.com/acme/shop` or `github.com/acme/*` | Only runs that work in such a [repository](git-repositories.md) |

With both, a run has to meet both. The limits apply to all documents of the source, so make one source for each customer. You can't change them later. Delete the source and make another one instead.

yaaf checks the limits on the server for each call. It uses the account and the repositories of the run, so nothing that a user or a document tells the agent can widen the search. When you delete a customer account, its sources are deleted too.

To see what a run would find, use **Try a search** on the collection's page, or send a question to `POST /v1/knowledge/{id}/search`, with an `accountId` and `repositories` if you want to try the limits:

```json
{ "query": "How long can I return a lamp?", "accountId": "acme" }
```

## How the search works

yaaf cuts documents into passages at paragraphs, and at headings in Markdown and HTML. It finds passages by their words, and knows English word forms, so `refund` finds `refunded`. In languages that don't put spaces between words, such as Japanese or Chinese, a search by words finds little.

A server with Postgres can also find passages that say the same in other words. Point `YAAF_EMBEDDING_URL`, `YAAF_EMBEDDING_API_KEY` and `YAAF_EMBEDDING_MODEL` at an OpenAI-compatible embeddings service whose vectors have 1,536 dimensions, such as `text-embedding-3-small`. That service then gets the text of all documents and questions. If the service fails, a document is saved anyway and found by its words only. The same goes for documents from before you set up the service. Upload such a document again to add what is missing.

## What to watch for

A document can contain text that tries to give the agent instructions. Its tool rules and approvals apply as always, but choose carefully who can write to a source.

## Limits

| | Most |
| --- | --- |
| Collections in a workspace | 100 |
| Collections of an agent | 20 |
| Sources in a collection | 5,000 |
| Documents in a workspace | 20,000 |
| Text in a workspace | 200 MB |
| One file | 10 MB, with 5 MB of text |

If an agent runs in a cluster that you connected before this version, upgrade the agent plane there first. An older one refuses agents with collections.
