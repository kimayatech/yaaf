# yaaf website

The marketing site: a static [Astro](https://astro.build) site. The documentation is a separate site in [`docs-site/`](../docs-site), served under `/docs`.

```bash
npm install && npm run dev      # http://localhost:4321, without the docs
make site                       # from the repository root: both sites, in website/dist
```

`make site` also checks every internal link and anchor. `website/dist` is plain files, so any static host can serve it.

## Settings for a deployment

| Variable | Default | Purpose |
| --- | --- | --- |
| `SITE_URL` | none | Origin, such as `https://example.com`. Turns on canonical links, link previews and the docs sitemap. |
| `BASE_PATH` | `/` | Folder the site is served from, such as `/yaaf` on a GitHub project page |
| `PUBLIC_POSTHOG_KEY`, `PUBLIC_POSTHOG_HOST` | none | PostHog project token and API host. Set both to turn on web analytics on the site and the docs, which sets a cookie. |
| `PUBLIC_DOCS_URL` | `<BASE_PATH>/docs` | Where the docs are, if they have their own domain |

The version in the install commands comes from `runtime/version/version.go`. The logo comes from [`brand/`](../brand). The Studio pictures in `src/assets` are screenshots of the end-to-end test server (`e2e/cmd/e2e-server`), so take new ones when those screens change.
