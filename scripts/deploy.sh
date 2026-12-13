#!/usr/bin/env bash
# Builds and pushes the image (unless --image is given), deploys Cloud Run service `rewind`
# (entrypoint /server) and Cloud Run job `rr-ingest` (same image, command /ingest).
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
  sha="$(git rev-parse HEAD)"
  image="${registry}/${PROJECT_ID}/rr/server:${sha:0:7}"
  # The commit is recorded as the code version only if the image is exactly
  # that commit: with uncommitted changes it is left unknown.
  code_version="$sha"
  if [[ -n "$(git status --porcelain)" ]]; then
    echo "WARNING: uncommitted changes: the image records no code version" >&2
    code_version=""
    image="${image}-dirty"
  fi
  gcloud auth configure-docker "$registry" --quiet >/dev/null
  docker buildx build --platform linux/amd64 --build-arg "CODE_VERSION=${code_version}" -t "$image" --push .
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
  --set-env-vars="RR_ENV=prod,RR_STORE=gcs,RR_BUCKET=${BUCKET},RR_PREFIX=prod,GOMEMLIMIT=850MiB"
  --set-secrets="RR_ADMIN_TOKEN=rr-admin-token:latest"
  --startup-probe="httpGet.port=8080,httpGet.path=/readyz,initialDelaySeconds=0,periodSeconds=2,timeoutSeconds=2,failureThreshold=30"
  --quiet
)

if [[ "$allow_unauthenticated" -eq 1 ]]; then
  deploy_args+=(--allow-unauthenticated)
fi

gcloud run deploy rewind "${deploy_args[@]}"

# The ingest job (blueprint §11): 2 vCPU, 4 GiB, 30 min, 1 retry. Phase 14
# measured a 1.56 GiB peak with 4 decoders on a 10-day window under 2 GiB;
# Phase 16 published the 28-day backfill (segment 68 MB against 56 MB, same
# 109 MB state), which puts a 30-hour catch-up window at about 1.6-1.75 GiB,
# too close to 2 GiB for unattended runs, so the job has 4 GiB and
# GOMEMLIMIT=3400MiB (cost in docs/cost.md: inside the jobs free tier).
# Invoked by Cloud Scheduler (scripts/scheduler.sh).
ingest_sa="rr-ingest@${PROJECT_ID}.iam.gserviceaccount.com"
gcloud run jobs deploy rr-ingest \
  --project="$PROJECT_ID" \
  --region="$REGION" \
  --image="$image" \
  --command=/ingest \
  --args=incremental,-decoders=4 \
  --tasks=1 \
  --max-retries=1 \
  --task-timeout=30m \
  --cpu=2 \
  --memory=4Gi \
  --service-account="$ingest_sa" \
  --set-env-vars="RR_JOB=1,RR_STORE=gcs,RR_BUCKET=${BUCKET},RR_PREFIX=prod,GOMEMLIMIT=3400MiB" \
  --quiet >&2

url="$(gcloud run services describe rewind --project="$PROJECT_ID" --region="$REGION" --format='value(status.url)')"
printf '%s\n' "$url"
