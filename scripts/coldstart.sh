#!/usr/bin/env bash
# The cold-start series (R34, R55): each iteration waits until service rewind
# has no instance, runs the k6 job once with cold.js (one request from
# us-central1), reads the server's coldload log line and appends both to
# results/raw/coldstart/<date>-cloud.jsonl. Iterations are 20 minutes apart.
#
# Nothing else may call or deploy the service while it runs; this script calls
# only the job, Monitoring, Logging and the bucket. An iteration that was not
# truly cold is recorded with "valid": false and why.
#
# Resumable: run it again and it continues the newest series until it has N
# iterations, keeping the 20 minutes.
#
# Usage: scripts/coldstart.sh [--iterations N] [--new] [--trial]
#   --new    start another series although the newest one is complete
#   --trial  one iteration to prove the script, kept under trial/
# Run unattended:
#   nohup scripts/coldstart.sh > /tmp/coldstart.log 2>&1 & sleep 5; cat /tmp/coldstart.log
set -euo pipefail

cd "$(dirname "$0")/.."

iterations=10
new=0
trial=0
while [[ $# -gt 0 ]]; do
  case "$1" in
    --iterations) iterations="${2:?--iterations needs a number}"; shift 2 ;;
    --new) new=1; shift ;;
    --trial) trial=1; shift ;;
    *) echo "Usage: $0 [--iterations N] [--new] [--trial]" >&2; exit 2 ;;
  esac
done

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
spacing=1200   # seconds between the end of one iteration and the next
zero_limit=1500 # seconds to wait for no instance

dir=results/raw/coldstart
mkdir -p "$dir"

log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*"; }

exec 9>"${TMPDIR:-/tmp}/routerewind-coldstart.lock"
flock -n 9 || { echo "ERROR: another coldstart.sh is running" >&2; exit 1; }

# series_file is the newest series, or a new one named after today.
series_file() {
  local latest today
  today="$(date -u +%F)"
  latest="$(find "$dir" -maxdepth 1 -name '*-cloud.jsonl' | sort | tail -n 1)"
  if [[ -n "$latest" && ("$(wc -l <"$latest")" -lt "$iterations" || "$new" -eq 0) ]]; then
    echo "$latest"
    return
  fi
  local f="$dir/${today}-cloud.jsonl" n=2
  while [[ -e "$f" ]]; do
    f="$dir/${today}.${n}-cloud.jsonl"
    n=$((n + 1))
  done
  echo "$f"
}

if [[ "$trial" -eq 1 ]]; then
  iterations=1
  mkdir -p "$dir/trial"
  file="$dir/trial/$(date -u +%Y%m%dT%H%M%SZ)-cloud.jsonl"
else
  file="$(series_file)"
fi
touch "$file"
series="$(basename "$file" -cloud.jsonl)"

# instances prints how many instances the service has, from the newest point of
# each instance_count series of the last 5 minutes (a service with none reports
# nothing). It fails if Monitoring cannot be read.
instances() {
  local token
  token="$(gcloud auth print-access-token)" || return 1
  curl -fsS -G --max-time 30 -H @<(printf 'Authorization: Bearer %s' "$token") \
    "https://monitoring.googleapis.com/v3/projects/${PROJECT_ID}/timeSeries" \
    --data-urlencode "filter=metric.type=\"run.googleapis.com/container/instance_count\" AND resource.type=\"cloud_run_revision\" AND resource.labels.service_name=\"${service}\" AND resource.labels.location=\"${region}\"" \
    --data-urlencode "interval.startTime=$(date -u -d '5 minutes ago' +%FT%TZ)" \
    --data-urlencode "interval.endTime=$(date -u +%FT%TZ)" |
    jq -r '[.timeSeries[]? | .points[0].value.int64Value | tonumber] | add // 0'
}

# wait_zero waits until two readings a minute apart are both zero. It returns 1
# if the limit passes first, 2 if Monitoring was never readable.
wait_zero() {
  local start=$SECONDS zeros=0 readings=0 n
  while true; do
    if n="$(instances)"; then
      readings=$((readings + 1))
      log "  instances: $n"
      if [[ "$n" == 0 ]]; then zeros=$((zeros + 1)); else zeros=0; fi
      [[ "$zeros" -ge 2 ]] && return 0
    else
      log "  instances: unreadable"
      zeros=0
    fi
    if ((SECONDS - start >= zero_limit)); then
      [[ "$readings" -gt 0 ]] && return 1
      return 2
    fi
    sleep 60
  done
}

# logs <filter> prints the matching log entries as a JSON array, retrying for
# two minutes while there is none: ingestion lags.
logs() {
  local out='[]' i
  for i in 1 2 3 4 5 6 7 8; do
    out="$(gcloud logging read "resource.type=\"cloud_run_revision\" AND resource.labels.service_name=\"${service}\" AND $1" \
      --project="$PROJECT_ID" --freshness=1d --limit=10 --format=json)" || out='[]'
    [[ "$(jq 'length' <<<"$out")" -gt 0 ]] && break
    sleep 15
  done
  printf '%s\n' "$out"
}

# run_iteration <number> <seconds it waited for zero> prints the record.
run_iteration() {
  local i="$1" waited="$2"
  local started execution object summary='null' cold='null' load='[]' access='[]' run_ok=1
  started="$(date -u +%FT%TZ)"

  log "  executing $job with cold.js" >&2
  execution="$(gcloud run jobs execute "$job" --project="$PROJECT_ID" --region="$region" \
    --args=run,/scripts/cold.js --wait --format='value(metadata.name)')" || run_ok=0

  # The summary this execution uploaded: the newest cold one, if it started now.
  object="$(gcloud storage ls "gs://${BUCKET}/results/load/*-cold-cloud.json" 2>/dev/null | sort | tail -n 1 || true)"
  if [[ -n "$object" ]]; then
    summary="$(gcloud storage cat "$object" 2>/dev/null)" || summary='null'
    if [[ "$(jq -r --arg t "$started" '.start[0:19] >= $t[0:19]' <<<"$summary" 2>/dev/null)" != true ]]; then
      summary='null'
      object=""
    fi
  fi
  [[ "$summary" != null ]] && cold="$(jq -c '.cold' <<<"$summary")"

  if [[ "$cold" != null ]]; then
    local request_id
    request_id="$(jq -r '.request_id // empty' <<<"$cold")"
    log "  reading the server's logs" >&2
    load="$(logs "jsonPayload.event=\"coldload\" AND timestamp>=\"${started}\"")"
    if [[ -n "$request_id" ]]; then
      access="$(logs "jsonPayload.request_id=\"${request_id}\" AND timestamp>=\"${started}\"")"
    fi
  fi

  # The generation loaded and its segment's size, read now: the ingest job
  # publishes every 6 hours and later deletes old segments.
  local segment='' segment_bytes=''
  segment="$(jq -r '[.[].jsonPayload.segment][-1] // empty' <<<"$load")"
  if [[ -n "$segment" ]]; then
    segment_bytes="$(gcloud storage objects describe "gs://${BUCKET}/${segment}" --format='value(size)' 2>/dev/null)" || segment_bytes=''
  fi

  # Cold means: the request answered 200, the instance that served it logged
  # this cold load, and that process started after the request was sent.
  jq -nc \
    --arg series "$series" --argjson i "$i" --argjson trial "$trial" --argjson waited "$waited" \
    --arg started "$started" --arg finished "$(date -u +%FT%TZ)" --arg execution "${execution:-}" \
    --arg object "$object" --argjson run_ok "$run_ok" --argjson cold "$cold" \
    --argjson load "$load" --argjson access "$access" --arg segment_bytes "$segment_bytes" '
    def epoch: (sub("\\.[0-9]+Z$"; "Z") | fromdateiso8601)
      + ((capture("\\.(?<f>[0-9]+)Z$") | "0.\(.f)" | tonumber) // 0);
    ($access[0].labels.instanceId) as $served
    | ([$load[] | select(.labels.instanceId == $served)][0]) as $mine
    | (if $mine then $mine else ($load | last) end) as $l
    | (if $run_ok == 0 then "the job execution failed"
       elif $cold == null then "no cold.js summary for this execution"
       elif $cold.status != 200 then "the request answered \($cold.status)"
       elif ($load | length) == 0 then "warm: no coldload log since the request"
       elif $served == null then "no access log for the request id"
       elif $mine == null then "warm: the instance that served the request logged no coldload"
       elif (($mine.timestamp | epoch) - $mine.jsonPayload.since_start_ms / 1000) < (($cold.sent_at | epoch) - 2)
         then "warm: the instance started before the request was sent"
       else "" end) as $why
    | {label: "cloud", series: $series, iteration: $i, trial: ($trial == 1),
       valid: ($why == ""), reason: $why, started_at: $started, finished_at: $finished,
       zero_wait_s: $waited, execution: $execution, summary_object: $object,
       generation: $l.jsonPayload.gen, segment: $l.jsonPayload.segment,
       segment_bytes: (if $segment_bytes == "" then null else ($segment_bytes | tonumber) end),
       served_by_instance: $served, request: $cold,
       coldload: (if $l then ($l.jsonPayload
         | {gen, read_ms, crc_ms, lpm_ms, forest_ms, validate_ms, load_ms, since_start_ms, bytes, prefixes, events, code_version})
         + {timestamp: $l.timestamp, instance_id: $l.labels.instanceId, revision: $l.resource.labels.revision_name}
         else null end)}'
}

skipped() {
  jq -nc --arg series "$series" --argjson i "$1" --argjson trial "$trial" --arg why "$2" --arg now "$(date -u +%FT%TZ)" \
    '{label: "cloud", series: $series, iteration: $i, trial: ($trial == 1), valid: false, reason: $why,
      started_at: $now, finished_at: $now, generation: null, segment: null, segment_bytes: null,
      request: null, coldload: null}'
}

done_so_far="$(wc -l <"$file")"
log "series $series: $done_so_far of $iterations iterations in $file"
if ((done_so_far >= iterations)); then
  log "complete; --new starts another series, --iterations N extends this one"
  exit 0
fi
remaining=$((iterations - done_so_far))
log "about $((remaining * 3 + (remaining - 1) * spacing / 60)) to $((remaining * 3 + (remaining - 1) * spacing / 60 + 18)) minutes left"

for ((i = done_so_far + 1; i <= iterations; i++)); do
  if ((i > 1)); then
    last="$(tail -n 1 "$file" | jq -r '.finished_at')"
    pause=$(($(date -u -d "$last" +%s) + spacing - $(date -u +%s)))
    if ((pause > 0)); then
      log "iteration $i: sleeping ${pause} s (20 min after the previous one)"
      sleep "$pause"
    fi
  fi
  log "iteration $i: waiting for no instance"
  began=$SECONDS
  status=0
  wait_zero || status=$?
  if ((status == 2)); then
    log "ERROR: Monitoring could not be read for ${zero_limit} s; nothing recorded. Run again to resume." >&2
    exit 1
  fi
  if ((status == 1)); then
    record="$(skipped "$i" "still had instances after ${zero_limit} s: not run")"
  else
    record="$(run_iteration "$i" $((SECONDS - began)))"
  fi
  printf '%s\n' "$record" >>"$file"
  log "iteration $i: $(jq -c '{valid, reason, ttfb_ms: .request.ttfb_ms, since_start_ms: .coldload.since_start_ms}' <<<"$record")"
done

log "done: $(jq -s 'map(select(.valid)) | length' "$file") valid of $(wc -l <"$file") in $file"
