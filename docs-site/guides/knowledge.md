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

yaaf reads PDF, Word (`.docx`), Markdown, HTML and other text files in UTF-8, such as CSV and JSON. A file can have at most 10 MB. `name` identifies the document in its source, so an upload with the same name replaces it. `url` is optional. The agent gets it with each passage, so it can link to the page. `title` is optional too, and defaults to the title in the file or the first heading.

From a PDF, yaaf takes the text of each page and marks where the page starts, so an agent can name the page. It can't read scans without a text layer, or files with a password. From a Word file it takes headings, lists, tables, text boxes and footnotes, but no pictures or comments. Save an old `.doc` file as `.docx` first.

## Take documents from a Git repository

Choose **Git repository** when you add a source, or set `kind` to `git`:

```json
{
  "name": "Handbook",
  "kind": "git",
  "git": { "url": "github.com/acme/handbook", "folder": "docs", "files": ["*.md"] }
}
```

`branch`, `folder` and `files` are optional. By default yaaf takes the main branch, all folders, and Markdown, text and HTML files. To take PDF and Word files too, list them, for example `["*.md", "*.pdf", "*.docx"]`. It reads a private repository with your workspace's [Git access](git-repositories.md).

yaaf looks for changes every hour. If your GitHub App sends its events to yaaf and is subscribed to **Push**, a push refreshes the source at once. You can also press **Refresh**, or call `POST /v1/knowledge/{id}/sources/{sourceId}/refresh`. A file that disappears from the repository disappears from the source too.

## Take documents from web pages

Choose **Web pages**, or set `kind` to `pages` and list the addresses:

```json
{ "name": "Help center", "kind": "pages", "pages": ["https://help.example.com/returns"] }
```

yaaf reads these pages only, and doesn't follow their links. It can't sign in or run JavaScript. It reads them again once a day. A page that answers 404 or 410 is removed. If a page can't be read for another reason, its last text stays.

If yaaf can't read a repository, a file or a page, the source says why in Studio, and in `sync` in the API.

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

A server with Postgres can also find passages that say the same in other words. Point `YAAF_EMBEDDING_URL`, `YAAF_EMBEDDING_API_KEY` and `YAAF_EMBEDDING_MODEL` at an OpenAI-compatible embeddings service whose vectors have 1,536 dimensions, such as `text-embedding-3-small`. That service then gets the text of all documents and questions. If the service fails, a document is saved anyway and found by its words only. The API then marks it with `wordsOnly`, and Studio says so. The same goes for documents from before you set up the service. Upload such a document again to add what is missing. After a failure, documents from repositories and web pages are completed with the next sync. Documents that a repository had before you set up the service are completed with its next commit.

## What to watch for

A document can contain text that tries to give the agent instructions. Its tool rules and approvals apply as always, but choose carefully who can write to a source. For a Git repository that is everyone who can push to the branch, and for a web page whoever runs the site.

## Limits

| | Most |
| --- | --- |
| Collections in a workspace | 100 |
| Collections of an agent | 20 |
| Sources in a collection | 5,000 |
| Documents in a workspace | 20,000 |
| Text in a workspace | 200 MB |
| One file | 10 MB, with 5 MB of text |
| Files that a source takes from a repository | 5,000, and 100 MB to download |
| Web pages in a source | 100 |

If an agent runs in a cluster that you connected before this version, upgrade the agent plane there first. An older one refuses agents with collections.
