#!/usr/bin/env bash
# F6 (blueprint §10, R61): abusive requests and clients that disconnect, on the
# live service. rrtool abuse sends a 2 MiB body (413), 10,001 pairs (422),
# text/plain (415), a bad IP (400), then 200 bulk requests of 10,000 pairs at
# once, each cancelled 20 ms after its body is written. Asserts: those answers,
# and goroutines back to the baseline +/- 2 within 1 s.
# /metrics is one instance's. The request log says which instance answered each
# reading; readings from two make the result partial (exit 3).
# Exit status: 0 pass, 1 an assertion failed, 3 partial or inconclusive.
# Usage: scripts/fail/F6.sh   (make fail-F6)
set -euo pipefail
# shellcheck source=scripts/fail/lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

start_log F6 cloud
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"; end_log' EXIT
load_cloud
guard_schedule 10
load_service
report="results/raw/fail/F6-$(date -u +%Y%m%dT%H%M%SZ)-cloud.json"
since="$(date -u +%FT%TZ)"
go build -o "$tmp/rrtool" ./cmd/rrtool
status=0
RR_ADMIN_TOKEN="$admin" "$tmp/rrtool" abuse -url "$service_url" -out "$report" || status=$?
echo "report: $report"
check "rrtool abuse: every assertion held (exit $status)" test "$status" -eq 0
[[ -s "$report" ]] || die "no report"

# Which instance answered each reading of /metrics that the assertion uses.
jq -r '.readings[] | select(.phase != "flood") | .request_id' "$report" | sort >"$tmp/wanted"
n="$(wc -l <"$tmp/wanted")"
filter='jsonPayload.msg="http request" AND jsonPayload.route="/metrics"'
for _ in $(seq 1 30); do
  service_log "$filter" >"$tmp/metrics.json"
  jq -r '.[] | "\(.jsonPayload.request_id) \(.labels.instanceId)"' "$tmp/metrics.json" | sort |
    join - "$tmp/wanted" >"$tmp/found"
  (($(wc -l <"$tmp/found") == n)) && break
  sleep 10
done
found="$(wc -l <"$tmp/found")"
instances="$(awk '{print $2}' "$tmp/found" | sort -u | wc -l)"
echo "$found of $n baseline and after readings found in the log, from $instances instance(s):"
awk '{print substr($2, 1, 16)}' "$tmp/found" | sort | uniq -c

sleep 30 # the flood's log lines
service_log 'jsonPayload.msg="http request" AND jsonPayload.route="/v1/enrich"' >"$tmp/enrich.json"
echo "/v1/enrich in the server's log, by instance and status (499: the client went away):"
jq -r '.[] | "\(.labels.instanceId[0:16]) \(.jsonPayload.status)"' "$tmp/enrich.json" | sort | uniq -c
refused="$(service_log 'logName:"run.googleapis.com%2Frequests" AND httpRequest.status=429' | jq length)"
echo "429 answers in Cloud Run's request log: $refused (no rate limiter of our own: 429 is Cloud Run at capacity, 2 instances x 80)"
check "the live service answers and /readyz is ready" service_ready
((failures == 0)) || finish
((found == n && instances == 1)) ||
  inconclusive "PARTIAL: every answer held, but the goroutine readings are not all known to be one instance's ($found of $n found, $instances instances)"
finish
