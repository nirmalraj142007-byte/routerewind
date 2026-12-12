#!/usr/bin/env bash
# Emergency kill switch for RouteRewind GCP resources.
# Usage: scripts/killswitch.sh [--undo]
set -euo pipefail

cd "$(dirname "$0")/.."

undo=0
while [[ $# -gt 0 ]]; do
  case "$1" in
    --undo)
      undo=1
      shift
      ;;
    *)
      echo "Usage: $0 [--undo]" >&2
      exit 2
      ;;
  esac
done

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

state_file=".killswitch-state"

if [[ "$undo" -eq 0 ]]; then
  # 1. Restrict ingress to internal only.
  gcloud run services update rewind \
    --project="$PROJECT_ID" \
    --region="$REGION" \
    --ingress=internal \
    --quiet

  # 2. Remove public allUsers invoker binding if present.
  policy="$(gcloud run services get-iam-policy rewind --project="$PROJECT_ID" --region="$REGION" --format=json)"
  if jq -e 'any(.bindings[]?; .role == "roles/run.invoker" and ((.members // []) | index("allUsers") != null))' <<<"$policy" >/dev/null; then
    gcloud run services remove-iam-policy-binding rewind \
      --project="$PROJECT_ID" \
      --region="$REGION" \
      --member="allUsers" \
      --role="roles/run.invoker" \
      --quiet >/dev/null
  fi

  # 3. Pause every ENABLED Cloud Scheduler job in the region and record them.
  touch "$state_file"
  scheduler_jobs="$(gcloud scheduler jobs list --project="$PROJECT_ID" --location="$REGION" --format=json)"
  while IFS= read -r job_name; do
    [[ -z "$job_name" ]] && continue
    gcloud scheduler jobs pause "$job_name" --project="$PROJECT_ID" --location="$REGION" --quiet
    if ! grep -qx "$job_name" "$state_file"; then
      printf '%s\n' "$job_name" >>"$state_file"
    fi
    echo "paused scheduler job: $job_name"
  done < <(jq -r '.[] | select(.state == "ENABLED") | .name | split("/")[-1]' <<<"$scheduler_jobs")

  # 4. Cancel running executions of every Cloud Run job in the region.
  # (A gcloud --filter on completionTime=null fails once executions exist.)
  running_execs="$(gcloud run jobs executions list --project="$PROJECT_ID" --region="$REGION" --format=json |
    jq -r '.[] | select(.status.completionTime == null) | .metadata.name')"
  while IFS= read -r exec_name; do
    [[ -z "$exec_name" ]] && continue
    gcloud run jobs executions cancel "$exec_name" --project="$PROJECT_ID" --region="$REGION" --quiet
    echo "cancelled execution: $exec_name"
  done <<<"$running_execs"

  echo "killswitch engaged: rewind ingress=internal, allUsers removed, scheduler paused, running executions cancelled"
else
  # 1. Restore public ingress.
  gcloud run services update rewind \
    --project="$PROJECT_ID" \
    --region="$REGION" \
    --ingress=all \
    --quiet

  # 2. Restore allUsers invoker binding.
  gcloud run services add-iam-policy-binding rewind \
    --project="$PROJECT_ID" \
    --region="$REGION" \
    --member="allUsers" \
    --role="roles/run.invoker" \
    --quiet >/dev/null

  # 3. Resume scheduler jobs that the killswitch paused.
  if [[ -f "$state_file" ]]; then
    while IFS= read -r job_name; do
      [[ -z "$job_name" ]] && continue
      gcloud scheduler jobs resume "$job_name" --project="$PROJECT_ID" --location="$REGION" --quiet
      echo "resumed scheduler job: $job_name"
    done <"$state_file"
    rm -f "$state_file"
  fi

  echo "killswitch undone: rewind ingress=all, allUsers restored"
fi
