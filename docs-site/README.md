# yaaf docs site

The public documentation, built with [Starlight](https://starlight.astro.build).

```bash
npm install && npm run dev      # http://localhost:4321/docs/
```

## Where the pages come from

| Pages | Edit |
| --- | --- |
| Guides, introduction, concepts, command line | `docs-site/guides/*.md` and `*.mdx` |
| Getting started, self-hosting, architecture, events | `docs/*.md` |
| Agent spec | `spec/schemadoc.go`, then `go run ./spec/cmd/specgen` |
| HTTP API | `docs/openapi.yaml` |
| JavaScript, React and Python clients | `clients/js/README.md`, `ui-kit/README.md`, `clients/python/README.md` |

`npm run sync` copies them into `src/content/docs`, which isn't committed. `dev` and `build` run it for you; run it again to see an edit while `dev` is running.

- Link to other files by their path in the repository. The sync turns those into page links, or into GitHub links for files that aren't on the site, and fails if a file doesn't exist.
- Use `.mdx` for a page with tabs or cards. Link to it by its real file name.
- Pictures go in `src/assets`. Link to them like any other file.
- To add a page, list it in `pages.mjs` and in the sidebar in `astro.config.mjs`.

## Settings for a deployment

| Variable | Default | Purpose |
| --- | --- | --- |
| `SITE_URL` | none | Origin, such as `https://example.com`. Turns on canonical links and the sitemap. |
| `BASE_PATH` | `/` | Folder that `/docs` is under |
| `DOCS_BASE` | `<BASE_PATH>/docs` | Where the docs are served. Use `/` for a separate docs domain. |
| `WEBSITE_URL` | `https://yaaf.ai/` | Where the logo links |
| `PUBLIC_POSTHOG_KEY`, `PUBLIC_POSTHOG_HOST` | none | PostHog project token and API host. Set both to turn on web analytics, which sets a cookie. |

`make site`, from the repository root, builds the docs and checks every internal link and anchor.

The Studio pictures in `src/assets` are screenshots of the end-to-end test server (`e2e/cmd/e2e-server`), so take new ones when those screens change.
