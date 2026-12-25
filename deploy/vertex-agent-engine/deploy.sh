#!/usr/bin/env bash
# Builds yaaf's workers image and deploys it to Vertex AI Agent Engine, then
# prints the engine's resource name for YAAF_VERTEX_AGENT_ENGINE.
#
#   deploy/vertex-agent-engine/deploy.sh --project my-project [--region us-central1]
#     [--service-account NAME@PROJECT.iam.gserviceaccount.com]  identity the agents run as
#     [--engine ID]    update this engine instead of creating one
#     [--image URI]    use an image already in Artifact Registry instead of building one
#     [--repository yaaf]  Artifact Registry repository for the built image
#     [--build-only]   build the image and print its address, for Studio's
#                      Fleet > Deploy cluster, instead of deploying an engine
#
# Needs gcloud, signed in with rights to Cloud Build, Artifact Registry and Vertex AI.
set -euo pipefail

project="" region=us-central1 account="" engine="" image="" repository=yaaf build_only=""
while [ $# -gt 0 ]; do
  case "$1" in
    --build-only) build_only=1; shift; continue ;;
    --project) project=$2 ;;
    --region) region=$2 ;;
    --service-account) account=$2 ;;
    --engine) engine=${2##*/} ;;
    --image) image=$2 ;;
    --repository) repository=$2 ;;
    *) echo "unknown option $1" >&2; exit 2 ;;
  esac
  shift 2
done
[ -n "$project" ] || { echo "--project is required" >&2; exit 2; }
root=$(cd "$(dirname "$0")/../.." && pwd)
api="https://$region-aiplatform.googleapis.com/v1beta1"

gcloud services enable aiplatform.googleapis.com artifactregistry.googleapis.com cloudbuild.googleapis.com --project "$project" --quiet
number=$(gcloud projects describe "$project" --format='value(projectNumber)')

if [ -z "$image" ]; then
  if ! gcloud artifacts repositories describe "$repository" --project "$project" --location "$region" >/dev/null 2>&1; then
    gcloud artifacts repositories create "$repository" --project "$project" --location "$region" --repository-format docker --quiet
  fi
  image="$region-docker.pkg.dev/$project/$repository/yaaf-agent-engine:$(date -u +%Y%m%d-%H%M%S)"
  gcloud builds submit "$root" --project "$project" --config "$root/deploy/vertex-agent-engine/cloudbuild.yaml" --substitutions "_IMAGE=$image" >&2
fi

call() { # method url [body]
  curl -sS -X "$1" "$2" -H "Authorization: Bearer $(gcloud auth print-access-token)" -H 'Content-Type: application/json' ${3:+-d "$3"}
}

# Google's service agents pull the image. The first call creates them in a new project.
call POST "https://serviceusage.googleapis.com/v1beta1/projects/$number/services/aiplatform.googleapis.com:generateServiceIdentity" '{}' >/dev/null
IFS=/ read -r host image_project repository _ <<<"$image"
for agent in gcp-sa-aiplatform gcp-sa-aiplatform-re; do
  gcloud artifacts repositories add-iam-policy-binding "$repository" --project "$image_project" --location "${host%-docker.pkg.dev}" \
    --member "serviceAccount:service-$number@$agent.iam.gserviceaccount.com" --role roles/artifactregistry.reader --quiet >/dev/null \
    || echo "warning: $agent could not be given access to the image" >&2
done

if [ -n "$build_only" ]; then
  echo "Workers image: $image"
  exit 0
fi

# No minimum instances (Google's default is 1), so an idle engine costs nothing.
# One turn per container at a time, so agents running side by side never share one.
body=$(IMAGE="$image" ACCOUNT="$account" python3 - <<'PY'
import json, os
spec = {
    "containerSpec": {"imageUri": os.environ["IMAGE"]},
    "agentFramework": "custom",
    "classMethods": [{"name": "stream_query", "api_mode": "stream"}],
    "deploymentSpec": {"minInstances": 0, "maxInstances": 10, "containerConcurrency": 1,
                       "resourceLimits": {"cpu": "2", "memory": "4Gi"}},
}
if os.environ["ACCOUNT"]:
    spec["serviceAccount"] = os.environ["ACCOUNT"]
print(json.dumps({"displayName": "yaaf-workers", "spec": spec}))
PY
)

field() { python3 -c '
import json, sys
d = json.load(sys.stdin)
if d.get("error"): sys.exit("Vertex AI: " + d["error"].get("message", str(d["error"])))
for k in sys.argv[1].split("."): d = d.get(k, "") if isinstance(d, dict) else ""
print(d)' "$1"; }

if [ -n "$engine" ]; then
  op=$(call PATCH "$api/projects/$project/locations/$region/reasoningEngines/$engine?updateMask=spec" "$body" | field name)
else
  op=$(call POST "$api/projects/$project/locations/$region/reasoningEngines" "$body" | field name)
fi
echo "Deploying (this takes a few minutes): $op" >&2
for _ in $(seq 120); do
  result=$(call GET "$api/$op")
  finished=$(field done <<<"$result") # stops here when the deployment failed
  if [ "$finished" = True ]; then
    echo "YAAF_VERTEX_AGENT_ENGINE=$(field response.name <<<"$result")"
    exit 0
  fi
  sleep 10
done
echo "still deploying after 20 minutes: check $op" >&2
exit 1
