#!/usr/bin/env bash
# Saves what Cloud Logging holds about service rewind for a time window
# (read-only):
#   <prefix>-requestlog-cloud.csv.gz  one line per request from the platform's
#     request log: arrival (Unix seconds), path, instance, status, latency (ms)
#   <prefix>-instances-cloud.jsonl    the server's coldload and swap lines and
#     the startup probes
# A file that exists is left as it is. Logging keeps the entries for 30 days.
#
# Usage: scripts/requestlog.sh <start RFC3339> <end RFC3339> <prefix>
# e.g.   scripts/requestlog.sh 2026-12-26T00:59:00Z 2026-12-26T01:07:20Z results/raw/k6/2026-12-26.2
set -euo pipefail

cd "$(dirname "$0")/.."

[[ $# -eq 3 ]] || { echo "Usage: $0 <start> <end> <prefix>" >&2; exit 2; }
start="$1"
end="$2"
prefix="$3"

if [[ -f .env.gcp ]]; then
  set -a
  # shellcheck disable=SC1091
  source .env.gcp
  set +a
fi
: "${PROJECT_ID:?PROJECT_ID must be set (in env or .env.gcp)}"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# entries <filter> prints every matching log entry, one a line.
entries() {
  local token page="" body res
  token="$(gcloud auth print-access-token)"
  while :; do
    body="$(jq -nc --arg p "$PROJECT_ID" --arg page "$page" \
      --arg f "resource.type=\"cloud_run_revision\" AND resource.labels.service_name=\"rewind\" AND timestamp>=\"${start}\" AND timestamp<=\"${end}\" AND $1" \
      '{resourceNames: ["projects/\($p)"], filter: $f, orderBy: "timestamp asc", pageSize: 1000}
       + (if $page == "" then {} else {pageToken: $page} end)')"
    res="$(curl -sS --fail-with-body --retry 8 --retry-delay 5 --retry-all-errors \
      -H @<(printf 'Authorization: Bearer %s' "$token") -H 'Content-Type: application/json' -d "$body" \
      'https://logging.googleapis.com/v2/entries:list?fields=nextPageToken,entries(timestamp,labels,resource/labels,httpRequest(latency,requestUrl,status),jsonPayload)')"
    jq -c '.entries[]?' <<<"$res"
    page="$(jq -r '.nextPageToken // empty' <<<"$res")"
    [[ -n "$page" ]] || break
    sleep 1
  done
}

csv="${prefix}-requestlog-cloud.csv.gz"
if [[ -e "$csv" ]]; then
  echo "$csv exists; left as it is"
else
  entries "logName=\"projects/${PROJECT_ID}/logs/run.googleapis.com%2Frequests\"" >"$tmp/requests"
  {
    echo "start_unix_s,path,instance,status,latency_ms"
    jq -r 'select(.httpRequest.latency)
      | (.timestamp | (.[0:19] + "Z" | fromdateiso8601) + (.[19:-1] | if . == "" then 0 else ("0" + . | tonumber) end)) as $t
      | [($t * 1000000 | round / 1000000),
         (.httpRequest.requestUrl | sub("^https?://[^/]+"; "") | sub("\\?.*"; "")),
         .labels.instanceId[-10:], .httpRequest.status,
         (.httpRequest.latency | rtrimstr("s") | tonumber * 1000000 | round / 1000)]
      | @csv' "$tmp/requests" | tr -d '"'
  } | gzip -9n >"$tmp/csv"
  cp "$tmp/csv" "$csv"
  echo "$csv: $(($(zcat "$csv" | wc -l) - 1)) requests"
fi

jsonl="${prefix}-instances-cloud.jsonl"
if [[ -e "$jsonl" ]]; then
  echo "$jsonl exists; left as it is"
else
  entries '(jsonPayload.event=("coldload" OR "swap") OR jsonPayload.path="/readyz")' >"$tmp/events"
  jq -c '{label: "cloud", timestamp, instance_id: .labels.instanceId, revision: .resource.labels.revision_name,
    event: .jsonPayload.event, path: .jsonPayload.path, status: .jsonPayload.status,
    gen: (.jsonPayload.gen // .jsonPayload.generation), load_ms: .jsonPayload.load_ms}
    | with_entries(select(.value != null))' "$tmp/events" >"$jsonl"
  echo "$jsonl: $(wc -l <"$jsonl") lines"
fi
