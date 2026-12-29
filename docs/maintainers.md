# Maintainer settings

These settings need a repository admin, so they are written down here rather than applied by automation.

## Protect `main`

In **Settings → Branches → Add branch ruleset** (target: `main`):

- Require a pull request before merging, with 1 approval. Dismiss stale approvals when new commits are pushed.
- Require status checks to pass, and require branches to be up to date. Required checks (job names from `.github/workflows/ci.yml`):
  - `Build and test (Go + TypeScript)`
  - `Browser end-to-end (Playwright)`
  - `Helm chart lint`
  - `Container images build`
  - `Visual snapshots` (baselines are rendered on CI's ubuntu-latest runner; to refresh them, take the actual images from the job's `visual-results` artifact)
- Block force pushes and deletions.
- Do not allow bypassing the above, including for admins, so every change to `main` goes through review and CI.

## Private vulnerability reporting

`SECURITY.md` sends reporters to a private GitHub form. GitHub offers it only on public repositories, so as soon as the repo is public, turn it on in **Settings → Security → Private vulnerability reporting**. Until then the link does not work.

## Releases

`.github/workflows/release.yml` runs only when a `v*` tag is pushed. It needs:

- An `NPM_TOKEN` repository secret with publish rights to the `@yaaf-ai` scope.
- A PyPI [trusted publisher](https://docs.pypi.org/trusted-publishers/) for the project `yaaf-ai`: repository `kimayatech/yaaf`, workflow `release.yml`, no environment. Add it as a pending publisher before the first release.
- Packages write permission for `GITHUB_TOKEN` to push images to GHCR. The workflow grants nothing by default and gives each job only what it needs (`contents: write` for the GitHub release, `packages: write` for images, `id-token: write` for npm provenance).

Before building anything it checks that the tag is a strict semantic version (`v1.2.3` or `v1.2.3-rc.1`) and runs a test gate (Go vet and race tests, the TypeScript builds and the Studio typecheck). Actions are pinned to full commit SHAs with the version in a comment; update the SHA and the comment together.

To change the version, edit `runtime/version/version.go`, `clients/js/package.json`, `ui-kit/package.json` (its version and its `@yaaf-ai/client` dependency), `studio/package.json`, `package.json` in each folder of `examples/`, `clients/python/pyproject.toml`, `deploy/helm/yaaf/Chart.yaml`, `deploy/helm/yaaf-dataplane/Chart.yaml`, and the image tags in `deploy/helm/yaaf/values.yaml`, `deploy/docker-compose.yml`, `README.md` and `docs/getting-started.md`, then run `npm install` to refresh the lockfile. `go test ./runtime/version` fails if any of them disagree. For the first stable release, also change `@yaaf-ai/react@next` and `@yaaf-ai/client@next` back to `@yaaf-ai/react` and `@yaaf-ai/client` and drop `--pre` from the Python install command.

Tag from `main` after CI is green, with the tag equal to `ui-kit/package.json`'s version (the workflow checks this before publishing anything): `git tag v0.3.0 && git push origin v0.3.0`. Tags with a suffix (`v0.3.0-rc.1`) are published as prereleases: a GitHub prerelease, no `latest` image tag, and npm dist-tag `next`.

The release also publishes the agent plane chart to `oci://ghcr.io/kimayatech/charts/yaaf-dataplane` under the same version. The Helm command in Studio and `yaaf cluster` install that chart, so a control plane built from an unreleased version shows a command that doesn't work yet.

After the first release, make all eight packages public (`charts/yaaf-dataplane`, `yaaf-controlplane`, `yaaf-dataplane`, and `yaaf-worker-claude`, `-openai`, `-pi`, `-python` and `-antigravity`) in **GitHub → Packages → Package settings**: packages created by Actions start private, so `docker pull` fails for everyone else until then.

## Live model tests

`.github/workflows/live-tests.yml` runs nightly and on demand. It calls the real Anthropic, OpenAI and Gemini APIs through yaaf's LLM proxy, which catches SDK changes the simulators cannot. It needs the repository secrets `ANTHROPIC_API_KEY`, `OPENAI_API_KEY` and `GEMINI_API_KEY` (keys with a low spend limit). A job fails if a key is missing or a test does not run.

With each provider, an agent has a whole conversation: the user connects an account, the agent calls a tool, waits for an approval, is refused one, and recalls an earlier message. The Claude job also uses DeepWiki, a public tool server. One more job moves a thread between the providers, has an agent ask an agent on another model, runs an eval, checks that a refused key ends the run with an error, and chats in Studio in a browser. The GitHub account and its tool server are simulated. Gemini on Vertex AI is not part of the nightly run: `TestE2E_LiveVertexGemini` needs Google Cloud credentials and `YAAF_LIVE_VERTEX_PROJECT`.
