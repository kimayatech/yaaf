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
| React and Python clients | `ui-kit/README.md`, `clients/python/README.md` |

`npm run sync` copies them into `src/content/docs`, which isn't committed. `dev` and `build` run it for you; run it again to see an edit while `dev` is running.

- Link to other files by their path in the repository. The sync turns those into page links, or into GitHub links for files that aren't on the site, and fails if a file doesn't exist.
- Use `.mdx` for a page with tabs or cards. Link to it by its real file name.
- Pictures go in `src/assets`. Link to them like any other file.
- To add a page, list it in `pages.mjs` and in the sidebar in `astro.config.mjs`.

## Settings for a deployment

`SITE_URL` and `BASE_PATH` work as for the [website](../website/README.md). For a separate docs domain, set `DOCS_BASE=/` and `WEBSITE_URL` to the marketing site's address.
