#!/usr/bin/env bash
# F4 (blueprint §10, R59): one bit of the newest segment flipped. A corrupt
# copy of the current generation G is published as G+1 (rrtool
# corrupt-publish: new objects, nothing overwritten). Asserts: the server
# refuses it (CRC error in its log), keeps serving G and /readyz says
# degraded; then, with G+1 still current, the process is ended
# (/admin/crash, no configuration change) and the fresh one, which holds
# nothing, serves the previous generation G, degraded. Then the good
# generation is published again as G+2.
#
# This changes PRODUCTION. It starts only 30 minutes or more after a scheduled
# ingest and 90 or more before the next (the job builds on the current
# generation), after the restore has been rehearsed with a dry run; and it
# restores on every way out, an interrupt included.
# Exit status: 0 pass, 1 an assertion failed, 3 inconclusive (nothing changed).
# Usage: scripts/fail/F4.sh   (make fail-F4)
# shellcheck disable=SC2016 # in single quotes, $g and $t are jq's
set -euo pipefail
# shellcheck source=scripts/fail/lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

# ingest_window: at least 30 min after the last scheduled ingest and 90 before
# the next (05:30, 11:30, 17:30, 23:30 IST).
ingest_window() {
  local now start since=1440 until_next=1440 s u
  now=$(((10#$(date -u +%H) * 60 + 10#$(date -u +%M) + 330) % 1440)) # IST, minutes of the day
  for start in 330 690 1050 1410; do
    s=$(((now - start + 1440) % 1440))
    u=$(((start - now + 1440) % 1440))
    ((s < since)) && since=$s
    ((u < until_next)) && until_next=$u
  done
  ((since >= 30 && until_next >= 90)) ||
    inconclusive "IST $(printf '%02d:%02d' $((now / 60)) $((now % 60))): $since min after the last ingest, $until_next before the next; F4 needs 30 and 90"
  echo "IST $(printf '%02d:%02d' $((now / 60)) $((now % 60))): $since min after the last scheduled ingest, $until_next before the next"
}

start_log F4 cloud
# On disk, not /tmp: that may be a RAM disk, and a generation is large.
tmp="$(mktemp -d /var/tmp/rr-f4.XXXXXX)"
corrupt_segment="" # set just before the corrupt commit, cleared once restored

# restore: while the manifest names the corrupt segment, publish the good copy.
restore() {
  local i current
  for i in 1 2 3 4 5 6; do
    if current="$(gcloud storage cat "$manifest_url" | jq -r .current.segment)" && [[ -n "$current" ]]; then
      if [[ "$current" != "$corrupt_segment" ]]; then
        corrupt_segment=""
        return 0
      fi
      echo "restoring: publishing the good generation over the corrupt one (try $i)"
      "$tmp/rrtool" publish -from-dir "$tmp/good" -prefix prod -bucket "$BUCKET" || true
    fi
    sleep 5
  done
  return 1
}

cleanup() {
  local status=$?
  trap '' INT TERM HUP
  set +e
  if [[ -n "$corrupt_segment" ]]; then
    echo "cleanup: the corrupt generation may be current"
    if restore; then
      echo "cleanup: restored; asking the server to load it"
      admin_curl -X POST "$service_url/admin/swap"
      printf '\n'
      curl -sS --max-time 60 "$service_url/readyz"
      printf '\n'
    else
      echo "RESTORE FAILED. The corrupt generation is still current. Run:"
      echo "  $tmp/rrtool publish -from-dir $tmp/good -prefix prod -bucket $BUCKET"
      end_log
      exit 1
    fi
  fi
  rm -rf "$tmp"
  end_log
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

load_cloud
ingest_window
no_running_execution
load_service

backup="results/raw/fail/F4-$(date -u +%Y%m%dT%H%M%SZ)-manifest-before.json"
objgen="$(save_manifest "$backup")"
gen="$(jq -r .current.gen "$backup")"
segment="$(jq -r .current.segment "$backup")"
state="$(jq -r .current.state "$backup")"
bad_gen=$((gen + 1))
good_gen=$((gen + 2))
echo "before: generation $gen ($segment), manifest object generation $objgen, saved to $backup"

# The server is healthy before anything is done to it.
curl -sS --max-time 60 "$service_url/readyz" >"$tmp/ready.json"
echo "readyz before: $(cat "$tmp/ready.json")"
jq -e --argjson g "$gen" '.ready and (.degraded | not) and .generation == $g' "$tmp/ready.json" >/dev/null ||
  die "the server is not ready on generation $gen before the test"

# ---- The restore, prepared and rehearsed first ----
mkdir -p "$tmp/good/prod" "$tmp/good/$(dirname "$segment")" "$tmp/good/$(dirname "$state")"
cp "$backup" "$tmp/good/prod/manifest.json"
gcloud storage cp "gs://${BUCKET}/$segment" "$tmp/good/$segment"
gcloud storage cp "gs://${BUCKET}/$state" "$tmp/good/$state"
go build -o "$tmp/rrtool" ./cmd/rrtool
echo "rehearsing the restore (rrtool publish -dry-run) ..."
"$tmp/rrtool" publish -from-dir "$tmp/good" -prefix prod -bucket "$BUCKET" -dry-run ||
  die "the restore does not work; nothing was changed"
pass "the good restore is prepared and verified (checksums, Validate, re-stamp round trip)"

corrupt=("$tmp/rrtool" corrupt-publish -from-dir "$tmp/good" -prefix prod -bucket "$BUCKET")
"${corrupt[@]}" -dry-run >"$tmp/plan.json"
echo "plan: $(cat "$tmp/plan.json")"
[[ "$(jq -r .good_segment "$tmp/plan.json")" == "$segment" ]] || die "the manifest moved: nothing was changed"
planned="$(jq -r .segment "$tmp/plan.json")"
ingest_window # the downloads took time
no_running_execution
[[ "$(manifest_generation)" == "$objgen" ]] || inconclusive "the manifest moved: nothing was changed"
curl -sS --max-time 60 -o /dev/null "$service_url/readyz" # keep the instance warm

# ---- The corrupt generation ----
since="$(date -u +%FT%TZ)"
corrupt_segment="$planned"
"${corrupt[@]}" >"$tmp/done.json"
check "corrupt generation $bad_gen committed" jq -e '.committed' "$tmp/done.json"
committed_at=$(date +%s)

swap() { admin_curl -o "$tmp/swap.json" -w '%{http_code}' -X POST "$service_url/admin/swap"; }
code=""
for _ in $(seq 1 10); do
  code="$(swap)"
  [[ "$code" != 409 ]] && break # 409: a poll was running
  sleep 2
done
echo "POST /admin/swap: $code $(cat "$tmp/swap.json")"
check "the swap to the corrupt generation failed (500)" test "$code" = 500

degraded=""
start=$(date +%s)
while (($(date +%s) - start <= 60)); do
  curl -sS --max-time 10 "$service_url/readyz" >"$tmp/ready.json" || true
  if jq -e '.degraded' "$tmp/ready.json" >/dev/null 2>&1; then
    degraded=yes
    break
  fi
  sleep 2
done
echo "readyz: $(cat "$tmp/ready.json")"
check "/readyz says degraded:true within 60 s" test "$degraded" = yes
check "/readyz is still ready, on generation $gen" jq -e --argjson g "$gen" '.ready and .generation == $g' "$tmp/ready.json"
curl -sS --max-time 30 "$service_url/v1/meta" >"$tmp/meta.json"
echo "meta: $(cat "$tmp/meta.json")"
check "/v1/meta: generation $gen, degraded" jq -e --argjson g "$gen" '.generation == $g and .degraded' "$tmp/meta.json"
t=$(($(date -u -d "$(jq -r .window_end "$tmp/meta.json")" +%s) - 3600))
curl -sS --max-time 30 "$service_url/v1/lookup?ip=8.8.8.8&t=$t" >"$tmp/lookup.json"
echo "lookup: $(cat "$tmp/lookup.json")"
check "a lookup still answers, from generation $gen" \
  jq -e --argjson g "$gen" '.generation == $g and (.origins | length) > 0' "$tmp/lookup.json"
curl -sS --max-time 30 -H 'Content-Type: application/json' \
  -d "{\"pairs\":[{\"ip\":\"1.1.1.1\",\"t\":$t},{\"ip\":\"8.8.8.8\",\"t\":$t}]}" "$service_url/v1/enrich" >"$tmp/enrich.json"
check "a bulk request still answers, from generation $gen" \
  jq -e --argjson g "$gen" '.generation == $g and (.results | length) == 2' "$tmp/enrich.json"

# ---- A cold start with the corrupt generation current ----
code="$(admin_curl -o "$tmp/crash.json" -w '%{http_code}' -X POST -d '{"confirm":"F7"}' "$service_url/admin/crash")"
echo "POST /admin/crash: $code $(cat "$tmp/crash.json")"
check "the process was ended (202)" test "$code" = 202
sleep 5
ids=()
for i in $(seq 1 10); do
  curl -sS --max-time 90 -D "$tmp/head.txt" "$service_url/v1/lookup?ip=8.8.8.8&t=$t" >"$tmp/lookup$i.json" || true
  id="$(tr -d '\r' <"$tmp/head.txt" | awk 'tolower($1) == "x-request-id:" {print $2}')"
  [[ -z "$id" ]] || ids+=("$id")
done
check "10 lookups after the crash all answer from generation $gen" \
  jq -es --argjson g "$gen" 'length == 10 and all(.generation == $g and (.origins | length) > 0)' "$tmp"/lookup[0-9]*.json
curl -sS --max-time 60 "$service_url/readyz" >"$tmp/ready.json" || true
echo "readyz after the crash: $(cat "$tmp/ready.json")"
check "/readyz after the crash: ready, degraded, generation $gen" \
  jq -e --argjson g "$gen" '.ready and .degraded and .generation == $g' "$tmp/ready.json"
# Only a process that holds nothing logs "fallback".
wait_service_log "jsonPayload.event=\"fallback\" AND jsonPayload.serving_gen=$gen AND jsonPayload.refused_gen=$bad_gen" 1 "$tmp/fallback.json" || true
jq -r '.[] | "\(.timestamp) instance \(.labels.instanceId[0:16]) \(.jsonPayload | tojson)"' "$tmp/fallback.json"
check "a fresh instance fell back from generation $bad_gen to $gen" jq -e 'length >= 1' "$tmp/fallback.json"
printf -v wanted '"%s" OR ' "${ids[@]}"
wait_service_log "jsonPayload.msg=\"http request\" AND jsonPayload.request_id=(${wanted% OR })" "${#ids[@]}" "$tmp/answers.json" || true
jq -r '.[] | .labels.instanceId[0:16]' "$tmp/answers.json" | sort | uniq -c | awk '{print "lookups answered by instance " $2 ": " $1}'
check "lookups after the crash were answered by the instance that fell back" \
  jq -e --slurpfile f "$tmp/fallback.json" '($f[0] | map(.labels.instanceId)) as $fresh | any(.[]; .labels.instanceId as $i | $fresh | index($i))' "$tmp/answers.json"

# ---- Restore ----
restore || die "the restore failed"
echo "corrupt generation was current for $(($(date +%s) - committed_at)) s"
code=""
for _ in $(seq 1 10); do
  code="$(swap)"
  [[ "$code" != 409 ]] && break
  sleep 2
done
echo "POST /admin/swap: $code $(cat "$tmp/swap.json")"
check "the swap to the restored generation succeeded, generation $good_gen" \
  jq -e --argjson g "$good_gen" '.generation == $g' "$tmp/swap.json"
# Another instance than the one swapped may answer: it polls every 5 minutes.
start=$(date +%s)
while (($(date +%s) - start <= 360)); do
  curl -sS --max-time 30 "$service_url/readyz" >"$tmp/ready.json" || true
  jq -e --argjson g "$good_gen" '(.degraded | not) and .generation == $g' "$tmp/ready.json" >/dev/null 2>&1 && break
  sleep 10
  swap >/dev/null || true
done
echo "readyz: $(cat "$tmp/ready.json")"
check "/readyz: ready, not degraded, generation $good_gen" \
  jq -e --argjson g "$good_gen" '.ready and (.degraded | not) and .generation == $g' "$tmp/ready.json"
curl -sS --max-time 30 "$service_url/v1/meta" >"$tmp/meta.json"
check "/v1/meta: generation $good_gen, not degraded" \
  jq -e --argjson g "$good_gen" '.generation == $g and (.degraded | not)' "$tmp/meta.json"
gcloud storage cat "$manifest_url" >"$tmp/after.json"
check "the manifest's current generation is $good_gen, and it loads" \
  test "$(jq -r .current.gen "$tmp/after.json")" = "$good_gen"
check "the restored window is generation $gen's" \
  test "$(jq -c .input_cursor "$tmp/after.json")" = "$(jq -c .input_cursor "$backup")"

# ---- The evidence in the server's log ----
filter="jsonPayload.event=\"swap_failed\" AND jsonPayload.gen=$bad_gen"
wait_service_log "$filter" 1 "$tmp/failed.json" || true
jq -r '.[] | "\(.timestamp) instance \(.labels.instanceId[0:16]) \(.jsonPayload | tojson)"' "$tmp/failed.json"
check "the server logged a checksum mismatch in section ev for generation $bad_gen, still serving $gen" \
  jq -e --argjson g "$gen" 'any(.[]; (.jsonPayload.err | contains("checksum mismatch: section ev")) and .jsonPayload.serving_gen == $g)' "$tmp/failed.json"
finish
