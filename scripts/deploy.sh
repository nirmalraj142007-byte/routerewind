#!/usr/bin/env bash
# Builds and pushes the server image (unless --image is given) and deploys Cloud Run service `rewind`.
# Usage: scripts/deploy.sh [--image <ref>]
set -euo pipefail

cd "$(dirname "$0")/.."

image=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --image)
      if [[ $# -lt 2 || -z "$2" ]]; then
        echo "ERROR: --image requires a non-empty image reference" >&2
        exit 2
      fi
      image="$2"
      shift 2
      ;;
    --image=*)
      image="${1#--image=}"
      if [[ -z "$image" ]]; then
        echo "ERROR: --image requires a non-empty image reference" >&2
        exit 2
      fi
      shift
      ;;
    *)
      echo "Usage: $0 [--image <ref>]" >&2
      exit 2
      ;;
  esac
done

if [[ -f .env.gcp ]]; then
  set -a
  # shellcheck disable=SC1091
  source .env.gcp
  set +a
fi

: "${PROJECT_ID:?PROJECT_ID must be set (in env or .env.gcp)}"
: "${REGION:?REGION must be set (in env or .env.gcp)}"
: "${BUCKET:?BUCKET must be set (in env or .env.gcp)}"

if [[ -z "$image" ]]; then
  registry="${REGION}-docker.pkg.dev"
  sha="$(git rev-parse --short HEAD)"
  image="${registry}/${PROJECT_ID}/rr/server:${sha}"
  gcloud auth configure-docker "$registry" --quiet >/dev/null
  docker buildx build --platform linux/amd64 -t "$image" --push .
fi

sa_email="rr-server@${PROJECT_ID}.iam.gserviceaccount.com"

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
