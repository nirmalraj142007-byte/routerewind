#!/usr/bin/env bash
# One load-test run (R54) and its evidence: scrapes /metrics, runs the Cloud Run
# job k6-load with mixed.js, scrapes again, copies the summary the job uploaded
# and reads Cloud Monitoring over the run window. Writes
# results/raw/k6/<date>-{mixed,metrics-before,metrics-after,monitoring}-cloud.json.
# A second run on the same day is written as <date>.2-..., so no run is lost.
# Then: go run ./cmd/rrtool loadreport
#
# /metrics is cumulative since its instance started, so the run first waits for
# the service to have no instance: the figures then hold this run only.
#
# It refuses to run within 30 minutes of the 6-hourly ingest (00, 06, 12 and
# 18 UTC). The admin token is read from Secret Manager and never printed.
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
service=rewind
job=k6-load
run_minutes=15 # the job's start-up and its 8.5 minutes, with room to spare
lag=240        # seconds Cloud Monitoring may lag behind

log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*"; }

# clear_of_ingest fails near the start of a 6-hourly ingest.
clear_of_ingest() {
  local since=$(((10#$(date -u +%H) % 6) * 60 + 10#$(date -u +%M))) # minutes since the last one
  if ((since < 30 || since + run_minutes > 330)); then
    echo "ERROR: within 30 minutes of the 6-hourly ingest; run between :30 after and $((30 + run_minutes)) minutes before 00/06/12/18 UTC" >&2
    return 1
  fi
}
clear_of_ingest

running="$(gcloud run jobs executions list --project="$PROJECT_ID" --region="$region" --format=json |
  jq -r '.[] | select(.status.completionTime == null) | .metadata.name')"
if [[ -n "$running" ]]; then
  echo "ERROR: a job execution is running: $running" >&2
  exit 1
fi

# instances prints the service's instance count from the newest points of the
# last 5 minutes (a service with none reports nothing).
instances() {
  local token
  token="$(gcloud auth print-access-token)"
  curl -fsS -G --max-time 30 -H @<(printf 'Authorization: Bearer %s' "$token") \
    "https://monitoring.googleapis.com/v3/projects/${PROJECT_ID}/timeSeries" \
    --data-urlencode "filter=metric.type=\"run.googleapis.com/container/instance_count\" AND resource.type=\"cloud_run_revision\" AND resource.labels.service_name=\"${service}\" AND resource.labels.location=\"${region}\"" \
    --data-urlencode "interval.startTime=$(date -u -d '5 minutes ago' +%FT%TZ)" \
    --data-urlencode "interval.endTime=$(date -u +%FT%TZ)" |
    jq -r '[.timeSeries[]? | .points[0].value.int64Value | tonumber] | add // 0'
}

log "waiting for no instance of $service (two readings a minute apart)"
zeros=0
waited=0
while ((zeros < 2)); do
  n="$(instances)"
  log "  instances: $n"
  if [[ "$n" == 0 ]]; then zeros=$((zeros + 1)); else zeros=0; fi
  if ((zeros < 2)); then
    if ((waited >= 1500)); then
      echo "ERROR: $service still has instances after ${waited} s" >&2
      exit 1
    fi
    sleep 60
    waited=$((waited + 60))
  fi
done

clear_of_ingest
dir=results/raw/k6
mkdir -p "$dir"
day="$(date -u +%F)"
name="$day"
n=2
while [[ -e "$dir/${name}-metrics-before-cloud.json" ]]; do
  name="${day}.${n}"
  n=$((n + 1))
done

url="$(gcloud run services describe "$service" --project="$PROJECT_ID" --region="$region" --format='value(status.url)')"
admin="$(gcloud secrets versions access latest --secret=rr-admin-token --project="$PROJECT_ID")"

# scrape <file> saves /metrics with the time it was read. The token goes to curl
# through a file descriptor, so it is on no command line.
scrape() {
  local body
  body="$(curl -fsS --max-time 60 -H @<(printf 'Authorization: Bearer %s' "$admin") "${url}/metrics")"
  jq --arg at "$(date -u +%FT%TZ)" '{label: "cloud", server: "Cloud Run service rewind, us-central1",
    client: "operator laptop (curl)", read_at: $at} + .' <<<"$body" >"$1"
}

log "scraping /metrics before"
scrape "$dir/${name}-metrics-before-cloud.json"

started="$(date -u +%FT%TZ)"
log "running $job with mixed.js"
job_ok=true
gcloud run jobs execute "$job" --project="$PROJECT_ID" --region="$region" \
  --args=run,/scripts/mixed.js --wait >&2 || job_ok=false
finished="$(date -u +%FT%TZ)"

# Requests that ended under 5 s ago are in neither window yet.
sleep 10
log "scraping /metrics after"
scrape "$dir/${name}-metrics-after-cloud.json"

execution="$(gcloud run jobs executions list --project="$PROJECT_ID" --region="$region" --job="$job" \
  --sort-by='~metadata.creationTimestamp' --limit=1 --format=json | jq -c '.[0] |
  {name: .metadata.name, started_at: .status.startTime, completed_at: .status.completionTime,
   succeeded: (.status.succeededCount // 0), cpu: .spec.template.spec.containers[0].resources.limits.cpu,
   memory: .spec.template.spec.containers[0].resources.limits.memory, image: .spec.template.spec.containers[0].image}')"

object="$(gcloud storage ls "gs://${BUCKET}/results/load/*-mixed-cloud.json" 2>/dev/null | sort | tail -n 1 || true)"
if [[ -n "$object" ]] &&
  [[ "$(gcloud storage cat "$object" | jq -r --arg t "$started" '.start[0:19] >= $t[0:19]')" == true ]]; then
  gcloud storage cp "$object" "$dir/${name}-mixed-cloud.json"
else
  log "ERROR: the job uploaded no summary for this run (see its log)" >&2
  object=""
fi

log "waiting ${lag} s for Cloud Monitoring"
sleep "$lag"

# query <metric> <filter> prints the raw time series over the run window, plus
# the two minutes after it, in which the last samples land.
window_end="$(date -u -d "$finished + 2 minutes" +%FT%TZ)"
query() {
  local token
  token="$(gcloud auth print-access-token)"
  curl -fsS -G --max-time 60 -H @<(printf 'Authorization: Bearer %s' "$token") \
    "https://monitoring.googleapis.com/v3/projects/${PROJECT_ID}/timeSeries" \
    --data-urlencode "filter=metric.type=\"run.googleapis.com/$1\" AND $2" \
    --data-urlencode "interval.startTime=${started}" \
    --data-urlencode "interval.endTime=${window_end}" |
    jq -c '.timeSeries // []'
}
svc="resource.type=\"cloud_run_revision\" AND resource.labels.service_name=\"${service}\" AND resource.labels.location=\"${region}\""
jb="resource.type=\"cloud_run_job\" AND resource.labels.job_name=\"${job}\" AND resource.labels.location=\"${region}\""

log "reading Cloud Monitoring"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
query container/instance_count "$svc" >"$tmp/instances"
query container/memory/utilizations "$svc" >"$tmp/memory"
query container/billable_instance_time "$svc" >"$tmp/billable"
query request_count "$svc" >"$tmp/requests"
query container/cpu/utilizations "$jb" >"$tmp/job_cpu"
query container/memory/utilizations "$jb" >"$tmp/job_memory"
jq -n --arg name "$name" --arg started "$started" --arg finished "$finished" --arg end "$window_end" \
  --arg read "$(date -u +%FT%TZ)" --arg object "$object" --argjson job_ok "$job_ok" --argjson execution "$execution" \
  --slurpfile instances "$tmp/instances" --slurpfile memory "$tmp/memory" --slurpfile billable "$tmp/billable" \
  --slurpfile requests "$tmp/requests" --slurpfile job_cpu "$tmp/job_cpu" --slurpfile job_memory "$tmp/job_memory" \
  '{label: "cloud", source: "Cloud Monitoring API v3", run: $name, window: {start: $started, job_returned: $finished, end: $end},
    read_at: $read, job_ok: $job_ok, execution: $execution, summary_object: $object,
    service: {instance_count: $instances[0], memory_utilizations: $memory[0], billable_instance_time: $billable[0],
      request_count: $requests[0]},
    job: {cpu_utilizations: $job_cpu[0], memory_utilizations: $job_memory[0]}}' >"$dir/${name}-monitoring-cloud.json"

log "done: $dir/${name}-*-cloud.json"
