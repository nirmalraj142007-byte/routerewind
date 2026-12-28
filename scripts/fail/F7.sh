#!/usr/bin/env bash
# F7 (blueprint §10, R62): the server crashed under load. The Cloud Run job
# k6-load runs f7.js (100 lookups a second for 2 minutes); 40 s into the load,
# POST /admin/crash ends the process. Asserts: the endpoint still wants the
# token and the confirm text; the crash is seen as errors; the first success of
# a request sent after the first error comes within 30 s. The k6 summary is
# saved as results/raw/fail/F7-<date>-cloud.json.
# Deploy the job first (scripts/deploy-k6.sh).
# Exit status: 0 pass, 1 an assertion failed, 3 inconclusive (nothing tested).
# Usage: scripts/fail/F7.sh   (make fail-F7)
# shellcheck disable=SC2016 # in single quotes, $g and $t are jq's
set -euo pipefail
# shellcheck source=scripts/fail/lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

start_log F7 cloud
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"; end_log' EXIT
load_cloud
guard_schedule 15
no_running_execution
load_service
running="$(gcloud run jobs executions list --job=k6-load "${gc[@]}" --format=json |
  jq -r '.[] | select(.status.completionTime == null) | .metadata.name')"
[[ -z "$running" ]] || inconclusive "a load test is running: $running"
gcloud run jobs describe k6-load "${gc[@]}" --format=json >"$tmp/job.json"
jq -r '.spec.template.spec.template.spec | "k6-load: \(.serviceAccountName), cpu \(.containers[0].resources.limits.cpu), \(.containers[0].image)"' "$tmp/job.json"
check "k6-load runs as rr-k6-load with 2 vCPU" jq -e \
  '.spec.template.spec.template.spec | (.serviceAccountName | startswith("rr-k6-load@")) and .containers[0].resources.limits.cpu == "2"' "$tmp/job.json"

# /admin/crash is closed without the token and without the confirm text.
crash_status() { curl -sS --max-time 30 -o /dev/null -w '%{http_code}' -X POST "$@" "$service_url/admin/crash"; }
code="$(crash_status -d '{"confirm":"F7"}')"
check "/admin/crash without a token: 401 ($code)" test "$code" = 401
code="$(crash_status -H 'Authorization: Bearer wrong' -d '{"confirm":"F7"}')"
check "/admin/crash with a wrong token: 401 ($code)" test "$code" = 401
code="$(admin_curl -o /dev/null -w '%{http_code}' -X POST -d '{"confirm":"yes"}' "$service_url/admin/crash")"
check "/admin/crash with the token and a wrong confirm: 400 ($code)" test "$code" = 400
((failures == 0)) || finish

lookups() { admin_curl "$service_url/metrics" | jq '.routes["/v1/lookup"].count // 0'; }
before="$(lookups)"
summaries() { gcloud storage ls "gs://${BUCKET}/results/load/*-f7-cloud.json" 2>/dev/null | sort || true; }
summaries >"$tmp/summaries.before"

since="$(date -u +%FT%TZ)"
execution="$(gcloud run jobs execute k6-load "${gc[@]}" --args=run,/scripts/f7.js --async --format='value(metadata.name)')"
echo "execution $execution"
loaded=""
for _ in $(seq 1 150); do
  now="$(lookups || echo 0)"
  if ((now - before > 100)); then
    loaded=yes
    break
  fi
  sleep 2
done
[[ -n "$loaded" ]] || die "no load reached the service"
echo "$(date -u +%FT%T.%3NZ) load is arriving; crashing in 40 s"
sleep 40
asked="$(date -u +%FT%T.%3NZ)"
code="$(admin_curl -o "$tmp/crash.json" -w '%{http_code}' -X POST -d '{"confirm":"F7"}' "$service_url/admin/crash")"
echo "$asked POST /admin/crash: $code $(cat "$tmp/crash.json")"
check "the crash was accepted (202)" test "$code" = 202

until gcloud run jobs executions describe "$execution" "${gc[@]}" --format=json |
  jq -e '.status.completionTime != null' >/dev/null; do sleep 10; done
new=""
for _ in $(seq 1 6); do
  new="$(comm -13 "$tmp/summaries.before" <(summaries) | tail -n 1)"
  [[ -n "$new" ]] && break
  sleep 10
done
[[ -n "$new" ]] || die "the job uploaded no summary (see its log)"
out="results/raw/fail/F7-$(date -u +%F)-cloud.json"
n=2
while [[ -e "$out" ]]; do
  out="results/raw/fail/F7-$(date -u +%F).$n-cloud.json"
  n=$((n + 1))
done
gcloud storage cp "$new" "$out"
echo "summary: $out"
jq '.f7' "$out"
jq -r '.metrics | to_entries[] | select(.key | test("^status_|^dropped_iterations$|^http_reqs$")) | "\(.key)=\(.value.values.count)"' "$out"

check "errors > 0: the crash was visible ($(jq .f7.errors "$out"))" jq -e '.f7.errors > 0' "$out"
recovery="$(jq -r '.f7.recovery_seconds // "never"' "$out")"
check "recovery under 30 s ($recovery s from the first error to the first later success)" \
  jq -e '.f7.recovery_seconds != null and .f7.recovery_seconds < 30' "$out"

# What happened on the server: the crash, the restart and the cold load.
filter='(jsonPayload.msg="crash requested" OR jsonPayload.event="coldload" OR textPayload:"Container called exit" OR textPayload:"STARTUP" OR textPayload:"Starting new instance")'
wait_service_log "$filter" 2 "$tmp/server.json" || true
jq -r '.[] | "\(.timestamp) instance \(.labels.instanceId // "?" | .[0:16]) \(.textPayload // (.jsonPayload | {msg, event, gen, load_ms, read_ms, since_start_ms} | with_entries(select(.value != null)) | tojson))"' "$tmp/server.json"
check "the server logged the crash request" jq -e 'any(.[]; .jsonPayload.msg == "crash requested")' "$tmp/server.json"
check "an instance loaded the generation again after the crash" \
  jq -e --arg t "$asked" 'any(.[]; .jsonPayload.event == "coldload" and .timestamp > $t)' "$tmp/server.json"
# Who answered in the 10 s after the crash. An instance already running takes
# over at once; a replacement has to load first, so with a single instance the
# recovery includes a cold start.
until_ts="$(date -u -d "@$(($(date -u -d "$asked" +%s) + 11))" +%FT%TZ)"
wait_service_log "logName:\"run.googleapis.com%2Frequests\" AND timestamp>=\"$asked\" AND timestamp<=\"$until_ts\"" 500 "$tmp/after.json" || true
echo "requests in the 10 s from the crash, by who answered (status, count, slowest):"
jq -r --slurpfile s "$tmp/server.json" --arg t "$asked" '
  ([$s[0][] | select(.jsonPayload.msg == "crash requested") | .labels.instanceId]) as $crashed |
  ([$s[0][] | select(.jsonPayload.event == "coldload" and .timestamp > $t) | .labels.instanceId]) as $new |
  group_by([.labels.instanceId, .httpRequest.status])[] |
  .[0].labels.instanceId as $i |
  "  instance \($i[0:16]) (\(if any($crashed[]; . == $i) then "crashed" elif any($new[]; . == $i) then "replacement" else "already running" end)): \(.[0].httpRequest.status) x \(length), slowest \([.[].httpRequest.latency | rtrimstr("s") | tonumber] | max) s"' "$tmp/after.json"
check "the live service answers and /readyz is ready" service_ready
finish
