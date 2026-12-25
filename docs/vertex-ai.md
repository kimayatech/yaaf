# Vertex AI

yaaf can use Vertex AI in two ways. They work separately or together:

- **Run agents on Vertex AI Agent Engine.** Google's managed runtime runs the agents' workers. Any harness and model provider works there.
- **Call Gemini through Vertex AI.** Agents on the Antigravity SDK use your Google Cloud project instead of a Gemini API key, wherever they run.

## Prepare Google Cloud

Studio shows these commands with your own values in **Fleet → Deploy cluster → GCP Vertex AI Agent Engine**. You need rights to manage IAM in the project.

Two service accounts are involved. Keep them apart, because agents can use everything their account can.

| Service account | Used for | Roles |
| --- | --- | --- |
| The control plane's | Creating, calling and deleting engines | `roles/aiplatform.user` on the project, and `roles/iam.serviceAccountUser` on the agents' account if yaaf creates the engine |
| The agents' | What agents run as on Agent Engine | None, or `roles/aiplatform.user` if they call Gemini through Vertex AI |

1. Turn on the API:

   ```bash
   gcloud services enable aiplatform.googleapis.com --project my-project
   ```

2. Give the control plane's service account access. On Cloud Run that is the service's own account; on GKE, the one linked through Workload Identity.

   ```bash
   gcloud projects add-iam-policy-binding my-project \
     --member serviceAccount:yaaf-controlplane@my-project.iam.gserviceaccount.com \
     --role roles/aiplatform.user --condition None
   ```

3. Create the agents' service account, and let the control plane start engines that run as it:

   ```bash
   gcloud iam service-accounts create yaaf-agents --project my-project
   gcloud iam service-accounts add-iam-policy-binding yaaf-agents@my-project.iam.gserviceaccount.com \
     --project my-project \
     --member serviceAccount:yaaf-controlplane@my-project.iam.gserviceaccount.com \
     --role roles/iam.serviceAccountUser
   ```

4. Only if agents call Gemini through Vertex AI:

   ```bash
   gcloud projects add-iam-policy-binding my-project \
     --member serviceAccount:yaaf-agents@my-project.iam.gserviceaccount.com \
     --role roles/aiplatform.user --condition None
   ```

A control plane outside Google Cloud can use a service account's JSON key: paste it in Studio when you deploy, or name its file in `GOOGLE_APPLICATION_CREDENTIALS`.

## Prepare the control plane

- **Public address:** agents on Agent Engine call back to the control plane for models and tools, so Google Cloud must be able to reach it. Set `YAAF_PUBLIC_URL` to its public https address. Callbacks use `/v1/worker-proxy` under that address, with a token that only works during their own run.
- **Authentication:** that address is public, so turn sign-in on with `YAAF_ENFORCE_AUTH=1`.
- **Several instances need Postgres and Redis:** any instance can then answer a callback, wherever the turn runs. What they share about a run is encrypted with that run's token. Without both, run one instance (on Cloud Run, set the maximum number of instances to 1). [Several instances](self-hosting.md#several-instances) has the details.

## Run agents on Agent Engine

1. Build the workers image from a checkout of this repository, at the version your control plane runs. The script prints the image's address.

   ```bash
   deploy/vertex-agent-engine/deploy.sh --project my-project --region us-central1 --build-only
   ```

2. In Studio, open **Fleet → Deploy cluster**, choose **GCP Vertex AI Agent Engine**, and fill in the project, region, image and agents' service account. yaaf creates the engine, which takes a few minutes. The cluster goes online once the engine has answered.
3. Select the cluster on each agent that should run there, or make it the default under **Settings**.

Models use the keys saved in Studio, as on the built-in cluster. `Bash` is off, because Agent Engine reuses containers between runs.

**Use an engine you deployed yourself:** run the script without `--build-only` and with `--service-account`. It prints the engine's name. In Studio, choose **Use existing** and paste it. The control plane then doesn't need `roles/iam.serviceAccountUser`.

**Upgrade:** update the engine when you upgrade yaaf, by running the script with `--engine <id>` and the same `--service-account`.

**Remove:** removing the cluster in Studio also deletes the engine if yaaf created it. An engine you deployed yourself stays.

### Run every agent there

To make Agent Engine the built-in cluster, start the control plane with the engine's name instead of adding a cluster in Studio:

```bash
YAAF_DRIVER=vertex-agent-engine
YAAF_VERTEX_AGENT_ENGINE=projects/my-project/locations/us-central1/reasoningEngines/1234567890
YAAF_PUBLIC_URL=https://yaaf.example.com
```

### Share an engine with customers

This is the setup we recommend for [open signup](self-hosting.md#open-signup). Customers can't see clusters you add in Studio, only the built-in one, so make the engine the built-in cluster as above. Then:

- **Give the engine a service account of its own, with no roles.** Without `--service-account`, agents run as Google's default account for the project. yaaf stops customers' agents from calling Gemini through Vertex AI there, and an account without roles keeps that true if something slips through. To call Gemini that way yourself, add a second engine in Fleet for your own agents.
- **Raise the engine's limits as you grow.** It runs one turn per instance and up to 10 instances (`maxInstances`), so 10 turns at once for everyone. Google also limits [calls per minute](https://docs.cloud.google.com/agent-builder/quotas) for each project and region. `YAAF_MAX_TURNS_PER_WORKSPACE` (2 by default) stops one customer from taking it all.
- **You pay for the compute.** A workspace's monthly budget covers model spend only.
- **Know what is shared.** Two turns never run in one container at the same time, and each turn's files are deleted when it ends, but the next turn in that container may be another customer's. Customers who need more than that, or `Bash`, can connect a cluster of their own.

To test against an emulator, set `YAAF_VERTEX_ENDPOINT` to its address. It gets no Google credentials.

For a BYOC agent plane with this driver, set `YAAF_WORKER_PROXY_URL` to a public URL that routes `/llm/` and `/mcp` to its proxies. Pin their ports with `YAAF_LLM_PROXY_PORT` and `YAAF_MCP_PROXY_PORT`.

## Call Gemini through Vertex AI

1. Start the control plane with `YAAF_ALLOW_VERTEX_ADC=1`, and enable the Google provider in **Integrations → Model providers**. It needs no key.
2. Set this on each agent that uses the Antigravity SDK:

   ```json
   {"runtime": {"harnessOverrides": {"antigravity-sdk": {"vertex": true, "project": "my-project"}}}}
   ```

Agents on Agent Engine call Gemini as the agents' service account. On the built-in cluster they use the control plane's credentials. [Antigravity SDK authentication](self-hosting.md#antigravity-sdk-antigravity-sdk-authentication) covers Express Mode, where credentials come from and locations.

## What it costs

- **Agent Engine:** Google bills the vCPU and memory of running instances. Each has 2 vCPUs and 4 GiB. Engines that yaaf or its script creates have no minimum instances, so they scale to zero when idle. Google's own default is 1. If you raise the minimum, check [Google's terms](https://docs.cloud.google.com/gemini/platform/scale/runtime/deploy-an-agent): idle time isn't billed while that setting is in preview, but that may change.
- **Gemini:** billed by tokens, with nothing to pay when unused.
- **Always there:** the workers image in Artifact Registry (about 0.6 GB), and your control plane.

[Google's pricing page](https://cloud.google.com/vertex-ai/pricing) has the current rates.

## Fix common problems

- **Google can't access the image:** the script gives Google's service agents access to it, which can take a minute to work. Wait a minute, remove the failed cluster and deploy again.
- **`iam.serviceAccounts.actAs` denied:** the control plane lacks `roles/iam.serviceAccountUser` on the agents' account.
- **Deploying says Google Cloud must be able to reach the control plane:** `YAAF_PUBLIC_URL` is missing or local.
- **Runs fail with 401 from the worker proxy:** the control plane runs more than one instance without Postgres and Redis, or the run had already ended.
- **Gemini answers 404:** the agent sets a `"location"` that doesn't serve the model. Leave it out to use `global`.
