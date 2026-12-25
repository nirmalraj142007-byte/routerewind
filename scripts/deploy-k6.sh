#!/usr/bin/env bash
# Builds and pushes the k6 image (loadtest/) and deploys the Cloud Run job
# k6-load, the load client of blueprint §10-11. It runs in us-central1, the
# service's region: latency measured from anywhere else would be mostly the
# network (G8). The job's default script is smoke.js; a run can pick another:
#   gcloud run jobs execute k6-load --region us-central1 \
#     --args=run,/scripts/mixed.js --wait
# The job needs `scripts/gcp-bootstrap.sh` to have granted it the admin token.
set -euo pipefail

cd "$(dirname "$0")/.."

if [[ -f .env.gcp ]]; then
  set -a
  # shellcheck disable=SC1091
  source .env.gcp
  set +a
fi

: "${PROJECT_ID:?PROJECT_ID must be set (in env or .env.gcp)}"
: "${BUCKET:?BUCKET must be set (in env or .env.gcp)}"

region=us-central1
registry="${region}-docker.pkg.dev"
sha="$(git rev-parse --short=7 HEAD)"
image="${registry}/${PROJECT_ID}/rr/k6:${sha}"
if [[ -n "$(git status --porcelain -- loadtest)" ]]; then
  echo "WARNING: uncommitted changes in loadtest/" >&2
  image="${image}-dirty"
fi

url="$(gcloud run services describe rewind --project="$PROJECT_ID" --region="$region" --format='value(status.url)')"

gcloud auth configure-docker "$registry" --quiet >/dev/null
docker buildx build --platform linux/amd64 -t "$image" --push loadtest

# The service account is named rr-k6-load, not rr-k6: account ids need 6
# characters. It may create objects under results/ and read the one secret.
gcloud run jobs deploy k6-load \
  --project="$PROJECT_ID" \
  --region="$region" \
  --image="$image" \
  --service-account="rr-k6-load@${PROJECT_ID}.iam.gserviceaccount.com" \
  --tasks=1 \
  --cpu=1 \
  --memory=1Gi \
  --max-retries=0 \
  --task-timeout=20m \
  --set-env-vars="RR_URL=${url},RR_CLIENT_REGION=${region},BUCKET=${BUCKET}" \
  --set-secrets="RR_ADMIN_TOKEN=rr-admin-token:latest" \
  --args=run,/scripts/smoke.js \
  --quiet

echo "k6-load -> ${image}, ${url}"
