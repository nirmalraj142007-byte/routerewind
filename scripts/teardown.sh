#!/usr/bin/env bash
# Tears down RouteRewind runtime cloud resources while keeping project, budget, secret, and WIF.
# Requires --yes.
set -euo pipefail

cd "$(dirname "$0")/.."

if [[ $# -ne 1 || "$1" != "--yes" ]]; then
  echo "Refusing to tear down without --yes." >&2
  echo "Usage: $0 --yes" >&2
  exit 2
fi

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

# 1. Delete Cloud Run service `rewind`.
if gcloud run services describe rewind --project="$PROJECT_ID" --region="$REGION" >/dev/null 2>&1; then
  gcloud run services delete rewind --project="$PROJECT_ID" --region="$REGION" --quiet
  echo "service rewind: deleted"
else
  echo "service rewind: absent"
fi

# 2. Delete all Cloud Run jobs in the region.
jobs="$(gcloud run jobs list --project="$PROJECT_ID" --region="$REGION" --format='value(metadata.name)')"
while IFS= read -r job; do
  [[ -z "$job" ]] && continue
  gcloud run jobs delete "$job" --project="$PROJECT_ID" --region="$REGION" --quiet
  echo "job ${job}: deleted"
done <<<"$jobs"

# 3. Delete all Cloud Scheduler jobs in the region.
sched_jobs="$(gcloud scheduler jobs list --project="$PROJECT_ID" --location="$REGION" --format='value(name)')"
while IFS= read -r sjob; do
  [[ -z "$sjob" ]] && continue
  sjob_short="${sjob##*/}"
  gcloud scheduler jobs delete "$sjob_short" --project="$PROJECT_ID" --location="$REGION" --quiet
  echo "scheduler job ${sjob_short}: deleted"
done <<<"$sched_jobs"

# 4. Delete Artifact Registry packages/images in repo `rr` (keeps repo, or removes all images).
packages="$(gcloud artifacts packages list --repository=rr --location="$REGION" --project="$PROJECT_ID" --format='value(name)' 2>/dev/null || true)"
while IFS= read -r pkg; do
  [[ -z "$pkg" ]] && continue
  pkg_short="${pkg##*/}"
  gcloud artifacts packages delete "$pkg_short" --repository=rr --location="$REGION" --project="$PROJECT_ID" --quiet
  echo "artifact package ${pkg_short}: deleted"
done <<<"$packages"

# 5. Delete bucket contents and bucket.
if gcloud storage buckets describe "gs://${BUCKET}" --project="$PROJECT_ID" >/dev/null 2>&1; then
  if [[ -n "$(gcloud storage ls "gs://${BUCKET}" --project="$PROJECT_ID" 2>/dev/null || true)" ]]; then
    gcloud storage rm -r "gs://${BUCKET}/**" --project="$PROJECT_ID" --quiet
  fi
  gcloud storage buckets delete "gs://${BUCKET}" --project="$PROJECT_ID" --quiet
  echo "bucket gs://${BUCKET}: deleted"
else
  echo "bucket gs://${BUCKET}: absent"
fi

echo "Teardown complete. Kept: project ($PROJECT_ID), billing budget, secret (rr-admin-token), and WIF pool/provider."
