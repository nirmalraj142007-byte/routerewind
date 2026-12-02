#!/usr/bin/env bash
# Builds and pushes the server image to Artifact Registry and deploys Cloud Run service `rewind`.
set -euo pipefail

cd "$(dirname "$0")/.."

if [[ ! -f .env.gcp ]]; then
  echo "ERROR: .env.gcp not found in $(pwd)" >&2
  exit 1
fi

set -a
# shellcheck disable=SC1091
source .env.gcp
set +a

: "${PROJECT_ID:?PROJECT_ID must be set in .env.gcp}"
: "${REGION:?REGION must be set in .env.gcp}"
: "${BUCKET:?BUCKET must be set in .env.gcp}"

registry="${REGION}-docker.pkg.dev"
sha="$(git rev-parse --short HEAD)"
image="${registry}/${PROJECT_ID}/rr/server:${sha}"
sa_email="rr-server@${PROJECT_ID}.iam.gserviceaccount.com"

gcloud auth configure-docker "$registry" --quiet >/dev/null

docker buildx build --platform linux/amd64 -t "$image" --push .

gcloud run deploy rewind \
  --project="$PROJECT_ID" \
  --region="$REGION" \
  --image="$image" \
  --service-account="$sa_email" \
  --cpu=1 \
  --memory=1Gi \
  --min-instances=0 \
  --max-instances=2 \
  --concurrency=80 \
  --cpu-boost \
  --timeout=30 \
  --allow-unauthenticated \
  --set-env-vars="RR_ENV=prod,RR_STORE=gcs,RR_BUCKET=${BUCKET},RR_SEGMENT=segments/prod/sample.rrwd,GOMEMLIMIT=850MiB" \
  --set-secrets="RR_ADMIN_TOKEN=rr-admin-token:latest" \
  --startup-probe="httpGet.port=8080,httpGet.path=/readyz,initialDelaySeconds=0,periodSeconds=2,timeoutSeconds=2,failureThreshold=30" \
  --quiet

url="$(gcloud run services describe rewind --project="$PROJECT_ID" --region="$REGION" --format='value(status.url)')"
printf '%s\n' "$url"
