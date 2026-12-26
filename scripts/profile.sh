#!/usr/bin/env bash
# CPU profiles of service rewind under light traffic, with and without forced
# reloads. The traffic is mixed.js at one fifth of its rate, run by the job
# k6-load in us-central1 (40 lookups/s and 1 bulk request/s in its hold). While
# it holds, four 25 s profiles are taken from the token-protected
# /debug/pprof/profile, alternately without and with reloads (POST /admin/swap,
# 2 s apart). Writes results/raw/pprof/<date>-{quiet,reload}{1,2}-cloud.pprof,
# <date>-profile-cloud.json, and the window's request log (requestlog.sh).
#
# Changes no code or configuration. The admin token is read from Secret Manager
# and never printed. Refuses to run within 30 minutes of the 6-hourly ingest.
set -euo pipefail

cd "$(dirname "$0")/.."

if [[ -f .env.gcp ]]; then
  set -a
  # shellcheck disable=SC1091
  source .env.gcp
  set +a
fi
: "${PROJECT_ID:?PROJECT_ID must be set (in env or .env.gcp)}"

region=us-central1
job=k6-load
seconds=25

log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*"; }

since=$(((10#$(date -u +%H) % 6) * 60 + 10#$(date -u +%M)))
if ((since < 30 || since + 15 > 330)); then
  echo "ERROR: within 30 minutes of the 6-hourly ingest" >&2
  exit 1
fi

running="$(gcloud run jobs executions list --project="$PROJECT_ID" --region="$region" --format=json |
  jq -r '.[] | select(.status.completionTime == null) | .metadata.name')"
[[ -z "$running" ]] || { echo "ERROR: a job execution is running: $running" >&2; exit 1; }

day="$(date -u +%F)"
dir=results/raw/pprof
prefix="$dir/${day}"
[[ ! -e "$prefix-profile-cloud.json" ]] || { echo "ERROR: $prefix-profile-cloud.json exists" >&2; exit 1; }

url="$(gcloud run services describe rewind --project="$PROJECT_ID" --region="$region" --format='value(status.url)')"
admin="$(gcloud secrets versions access latest --secret=rr-admin-token --project="$PROJECT_ID")"
auth() { printf 'Authorization: Bearer %s' "$admin"; }

started="$(date -u +%FT%TZ)"
execution="$(gcloud run jobs execute "$job" --project="$PROJECT_ID" --region="$region" --async \
  --args=run,--execution-segment=0:1/5,/scripts/mixed.js --format='value(metadata.name)')"
log "started $execution (mixed.js, execution segment 0:1/5)"

# k6 calls /v1/meta in setup, right before its scenarios start.
t0=""
for _ in $(seq 1 40); do
  t0="$(gcloud logging read "resource.type=\"cloud_run_revision\" AND resource.labels.service_name=\"rewind\" AND jsonPayload.path=\"/v1/meta\" AND timestamp>=\"${started}\"" \
    --project="$PROJECT_ID" --order=asc --limit=1 --format='value(timestamp)')"
  [[ -n "$t0" ]] && break
  sleep 5
done
[[ -n "$t0" ]] || { echo "ERROR: the job's traffic did not start" >&2; exit 1; }
t0s="$(date -u -d "$t0" +%s)"
log "traffic started at $t0"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
captures='[]'

# capture <name> <offset s> <reload 0|1>
capture() {
  local name="$1" offset="$2" reload="$3" wait swaps=0 begin code pid
  wait=$((t0s + offset - $(date -u +%s)))
  ((wait > 0)) && sleep "$wait"
  begin="$(date -u +%FT%T.%3NZ)"
  log "capturing $name"
  curl -fsS --max-time $((seconds + 15)) -H @<(auth) \
    "$url/debug/pprof/profile?seconds=${seconds}" -o "$prefix-$name-cloud.pprof" &
  pid=$!
  if ((reload)); then
    sleep 1
    while (($(date -u +%s) < t0s + offset + seconds - 3)); do
      code="$(curl -sS --max-time 20 -o /dev/null -w '%{http_code}' -X POST -H @<(auth) "$url/admin/swap")"
      [[ "$code" == 200 ]] && swaps=$((swaps + 1))
      sleep 2
    done
  fi
  wait "$pid"
  captures="$(jq -c --arg n "$name" --arg b "$begin" --arg e "$(date -u +%FT%T.%3NZ)" --argjson r "$reload" \
    --argjson s "$seconds" --argjson swaps "$swaps" \
    '. + [{name: $n, reload: ($r == 1), begin: $b, end: $e, seconds: $s, forced_swaps_ok: $swaps}]' <<<"$captures")"
}

capture quiet1 345 0
capture reload1 376 1
capture quiet2 410 0
capture reload2 440 1

log "waiting for the job to finish"
for _ in $(seq 1 60); do
  done_at="$(gcloud run jobs executions describe "$execution" --project="$PROJECT_ID" --region="$region" \
    --format='value(status.completionTime)')"
  [[ -n "$done_at" ]] && break
  sleep 10
done
finished="$(date -u +%FT%TZ)"
sleep 30 # for the log to arrive

jq -n --arg e "$execution" --arg t0 "$t0" --arg f "$finished" --argjson c "$captures" \
  '{label: "cloud", server: "Cloud Run service rewind, us-central1", profile_client: "operator laptop (curl)",
    traffic: "job k6-load in us-central1, mixed.js, execution segment 0:1/5", execution: $e, traffic_start: $t0,
    finished: $f, captures: $c}' >"$prefix-profile-cloud.json"

scripts/requestlog.sh "$t0" "$finished" "$prefix-profile"
log "done: $prefix-*"
