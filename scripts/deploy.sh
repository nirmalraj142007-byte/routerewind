#!/usr/bin/env bash
# Builds and pushes the server image (unless --image is given) and deploys Cloud Run service `rewind`.
# Local path (no --image): builds/pushes and includes --allow-unauthenticated for first-time setup.
# CI path (--image <ref>): deploys the prebuilt image without modifying IAM or ingress.
# Usage: scripts/deploy.sh [--image <ref>]
set -euo pipefail

cd "$(dirname "$0")/.."

image=""
allow_unauthenticated=1
while [[ $# -gt 0 ]]; do
  case "$1" in
    --image)
      if [[ $# -lt 2 || -z "$2" ]]; then
        echo "ERROR: --image requires a non-empty image reference" >&2
        exit 2
      fi
      image="$2"
      allow_unauthenticated=0
      shift 2
      ;;
    --image=*)
      image="${1#--image=}"
      if [[ -z "$image" ]]; then
        echo "ERROR: --image requires a non-empty image reference" >&2
        exit 2
      fi
      allow_unauthenticated=0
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

deploy_args=(
  --project="$PROJECT_ID"
  --region="$REGION"
  --image="$image"
  --service-account="$sa_email"
  --cpu=1
  --memory=1Gi
  --min-instances=0
  --max-instances=2
  --concurrency=80
  --cpu-boost
  --timeout=30
  --set-env-vars="RR_ENV=prod,RR_STORE=gcs,RR_BUCKET=${BUCKET},RR_SEGMENT=segments/prod/sample.rrwd,GOMEMLIMIT=850MiB"
  --set-secrets="RR_ADMIN_TOKEN=rr-admin-token:latest"
  --startup-probe="httpGet.port=8080,httpGet.path=/readyz,initialDelaySeconds=0,periodSeconds=2,timeoutSeconds=2,failureThreshold=30"
  --quiet
)

if [[ "$allow_unauthenticated" -eq 1 ]]; then
  deploy_args+=(--allow-unauthenticated)
fi

gcloud run deploy rewind "${deploy_args[@]}"

url="$(gcloud run services describe rewind --project="$PROJECT_ID" --region="$REGION" --format='value(status.url)')"
printf '%s\n' "$url"
