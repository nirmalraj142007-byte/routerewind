#!/usr/bin/env bash
# Post-session stop checklist verifying scale-to-zero and cost guardrails (blueprint §11).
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

failed=0

pass() { printf 'PASS: %s\n' "$1"; }
fail() { printf 'FAIL: %s\n' "$1"; failed=$((failed + 1)); }

# 1. Cloud Run service min-instances must be 0 (absent or "0").
if gcloud run services describe rewind --project="$PROJECT_ID" --region="$REGION" >/dev/null 2>&1; then
  min_scale="$(gcloud run services describe rewind --project="$PROJECT_ID" --region="$REGION" \
    --format="value(spec.template.metadata.annotations['autoscaling.knative.dev/minScale'])")"
  if [[ -z "$min_scale" || "$min_scale" == "0" ]]; then
    pass "rewind min-instances=${min_scale:-0}"
  else
    fail "rewind min-instances=${min_scale} (expected 0)"
  fi
else
  pass "rewind service not deployed (0 instances)"
fi

# 2. No running Cloud Run job executions.
# (A gcloud --filter on completionTime=null fails once executions exist.)
running_execs="$(gcloud run jobs executions list --project="$PROJECT_ID" --region="$REGION" --format=json |
  jq -r '.[] | select(.status.completionTime == null) | .metadata.name')"
if [[ -z "$running_execs" ]]; then
  pass "no running Cloud Run job executions"
else
  fail "running Cloud Run job executions found: $running_execs"
fi

# 3. Cloud Scheduler: rr-ingest-6h exists in the expected state (ENABLED from
# Phase 15 on; EXPECT_SCHEDULER=PAUSED after scripts/killswitch.sh), and no
# other Scheduler job exists.
expect_sched="${EXPECT_SCHEDULER:-ENABLED}"
scheduler_json="$(gcloud scheduler jobs list --project="$PROJECT_ID" --location="$REGION" --format=json)"
sched_state="$(jq -r '[.[] | select(.name | endswith("/rr-ingest-6h")) | .state][0] // "MISSING"' <<<"$scheduler_json")"
sched_sched="$(jq -r '[.[] | select(.name | endswith("/rr-ingest-6h")) | "\(.schedule) \(.timeZone)"][0] // ""' <<<"$scheduler_json")"
others="$(jq -r '[.[] | select(.name | endswith("/rr-ingest-6h") | not) | .name | split("/")[-1]] | join(", ")' <<<"$scheduler_json")"
if [[ "$sched_state" == "$expect_sched" && "$sched_sched" == "0 */6 * * * UTC" ]]; then
  pass "scheduler rr-ingest-6h=${sched_state} (expected ${expect_sched}), '${sched_sched}'"
else
  fail "scheduler rr-ingest-6h=${sched_state} '${sched_sched}' (expected ${expect_sched}, '0 */6 * * * UTC')"
fi
if [[ -n "$others" ]]; then
  fail "unexpected scheduler jobs: ${others}"
fi

# 3b. The ingest job keeps its caps: 1 task, 1 retry, 30 min, 2 vCPU, 2 GiB.
if job_json="$(gcloud run jobs describe rr-ingest --project="$PROJECT_ID" --region="$REGION" --format=json 2>/dev/null)"; then
  caps="$(jq -r '.spec.template.spec as $e | .spec.template.spec.template.spec as $t |
    "tasks=\($e.taskCount // 1) retries=\($t.maxRetries) timeout=\($t.timeoutSeconds) cpu=\($t.containers[0].resources.limits.cpu) memory=\($t.containers[0].resources.limits.memory)"' <<<"$job_json")"
  if [[ "$caps" == "tasks=1 retries=1 timeout=1800 cpu=2 memory=2Gi" ]]; then
    pass "job rr-ingest ${caps}"
  else
    fail "job rr-ingest ${caps} (expected tasks=1 retries=1 timeout=1800 cpu=2 memory=2Gi)"
  fi
else
  fail "job rr-ingest not found"
fi

# 4. No Compute Engine instances.
enabled_apis="$(gcloud services list --enabled --project="$PROJECT_ID" --format='value(config.name)')"
if grep -qx "compute.googleapis.com" <<<"$enabled_apis"; then
  compute_instances="$(gcloud compute instances list --project="$PROJECT_ID" --format='value(name)')"
  if [[ -z "$compute_instances" ]]; then
    pass "no Compute Engine instances"
  else
    fail "Compute Engine instances found: $compute_instances"
  fi
else
  pass "no Compute Engine instances (compute API disabled)"
fi

# 5. No Cloud SQL instances.
if grep -qx "sqladmin.googleapis.com" <<<"$enabled_apis"; then
  sql_instances="$(gcloud sql instances list --project="$PROJECT_ID" --format='value(name)')"
  if [[ -z "$sql_instances" ]]; then
    pass "no Cloud SQL instances"
  else
    fail "Cloud SQL instances found: $sql_instances"
  fi
else
  pass "no Cloud SQL instances (sqladmin API disabled)"
fi

# 6. Bucket size under 2 GB (2147483648 bytes).
limit_bytes=2147483648
if gcloud storage buckets describe "gs://${BUCKET}" --project="$PROJECT_ID" >/dev/null 2>&1; then
  du_out="$(gcloud storage du -s "gs://${BUCKET}" --project="$PROJECT_ID" 2>/dev/null || true)"
  bucket_bytes="$(awk '{sum += $1} END {printf "%.0f", sum+0}' <<<"$du_out")"
  if [[ "$bucket_bytes" -lt "$limit_bytes" ]]; then
    pass "bucket gs://${BUCKET} size=${bucket_bytes} bytes (< 2 GB)"
  else
    fail "bucket gs://${BUCKET} size=${bucket_bytes} bytes (>= 2 GB)"
  fi
else
  fail "bucket gs://${BUCKET} not found"
fi

echo "Reminder: check Cloud Console -> Billing -> Reports (today should be under \$0.10)."

if [[ "$failed" -gt 0 ]]; then
  exit 1
fi
