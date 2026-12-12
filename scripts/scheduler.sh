#!/usr/bin/env bash
# Creates or updates Cloud Scheduler job rr-ingest-6h, which runs Cloud Run job
# rr-ingest every 6 hours UTC (blueprint §11), and grants rr-scheduler
# roles/run.invoker on that job only. Idempotent; leaves the Scheduler job
# ENABLED (scripts/killswitch.sh pauses it).
#
# The target is a Google API (the Cloud Run Admin API's jobs.run), not a Cloud
# Run URL, so Scheduler authenticates with an OAuth access token of
# rr-scheduler (--oauth-service-account-email), not an OIDC ID token.
# A trigger that is retried or fires twice is harmless: the job's manifest
# commit is compare-and-swap, and a run that finds its window already
# published exits 0 without publishing.
#
# Run after scripts/deploy.sh has created the job.
# Usage: scripts/scheduler.sh
set -euo pipefail

cd "$(dirname "$0")/.."

if [[ -f .env.gcp ]]; then
  set -a
  # shellcheck disable=SC1091
  source .env.gcp
  set +a
fi

: "${PROJECT_ID:?PROJECT_ID must be set (in env or .env.gcp)}"
: "${REGION:?REGION must be set (in env or .env.gcp)}"

job=rr-ingest
sched=rr-ingest-6h
schedule="0 */6 * * *"
sa="rr-scheduler@${PROJECT_ID}.iam.gserviceaccount.com"
uri="https://run.googleapis.com/v2/projects/${PROJECT_ID}/locations/${REGION}/jobs/${job}:run"

if ! gcloud run jobs describe "$job" --project="$PROJECT_ID" --region="$REGION" >/dev/null 2>&1; then
  echo "ERROR: Cloud Run job ${job} not found in ${REGION}; run scripts/deploy.sh first" >&2
  exit 1
fi

# 1. rr-scheduler may run this job and nothing else (no project-level role).
gcloud run jobs add-iam-policy-binding "$job" \
  --project="$PROJECT_ID" \
  --region="$REGION" \
  --member="serviceAccount:${sa}" \
  --role=roles/run.invoker \
  --quiet >/dev/null
echo "iam: ${sa} has roles/run.invoker on job ${job}"

# 2. The Scheduler job.
common=(
  --project="$PROJECT_ID"
  --location="$REGION"
  --schedule="$schedule"
  --time-zone=UTC
  --uri="$uri"
  --http-method=POST
  --message-body='{}'
  --oauth-service-account-email="$sa"
  --oauth-token-scope=https://www.googleapis.com/auth/cloud-platform
  --attempt-deadline=180s
  --description="Runs Cloud Run job ${job} (incremental ingest) every 6 h UTC"
  --quiet
)
if gcloud scheduler jobs describe "$sched" --project="$PROJECT_ID" --location="$REGION" >/dev/null 2>&1; then
  gcloud scheduler jobs update http "$sched" "${common[@]}" --update-headers=Content-Type=application/json >/dev/null
  echo "scheduler ${sched}: updated"
else
  gcloud scheduler jobs create http "$sched" "${common[@]}" --headers=Content-Type=application/json >/dev/null
  echo "scheduler ${sched}: created"
fi

state="$(gcloud scheduler jobs describe "$sched" --project="$PROJECT_ID" --location="$REGION" --format='value(state)')"
if [[ "$state" == "PAUSED" ]]; then
  gcloud scheduler jobs resume "$sched" --project="$PROJECT_ID" --location="$REGION" --quiet >/dev/null
  state="$(gcloud scheduler jobs describe "$sched" --project="$PROJECT_ID" --location="$REGION" --format='value(state)')"
fi
gcloud scheduler jobs describe "$sched" --project="$PROJECT_ID" --location="$REGION" \
  --format='table(name.basename(), state, schedule, timeZone, httpTarget.uri, httpTarget.oauthToken.serviceAccountEmail)'
if [[ "$state" != "ENABLED" ]]; then
  echo "ERROR: scheduler ${sched} is ${state}, expected ENABLED" >&2
  exit 1
fi
