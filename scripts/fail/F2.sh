#!/usr/bin/env bash
# F2 (blueprint §10, R57): two ingest jobs at once. Asserts: both executions
# succeed, exactly one loses the manifest race (HTTP 412) and the manifest
# advances by exactly one generation.
# Runs on the live Cloud Run job and bucket. It needs input newer than the
# published window; without it, or if the two runs do not overlap, the attempt
# is inconclusive (exit 3), not a pass.
# Exit status: 0 pass, 1 an assertion failed, 3 inconclusive.
# Usage: scripts/fail/F2.sh   (make fail-F2)
set -euo pipefail
# shellcheck source=scripts/fail/lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

start_log F2 cloud
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"; end_log' EXIT
load_cloud
guard_schedule 20
no_running_execution
job_has_no_hook || die "job $job has RR_FAIL_AT saved on it (or cannot be read)"

objgen="$(save_manifest "$tmp/before.json")"
gen="$(jq -r .current.gen "$tmp/before.json")"
end="$(window_end "$tmp/before.json")"
echo "before: manifest gen $gen, object generation $objgen, window ends $(date -u -d "@$end" +%FT%TZ)"
update_published "$end" || inconclusive "nothing new: the archive has no update file after the window yet"
(($(date -u +%s) - end <= 6 * 3600)) ||
  inconclusive "more than one 6 h window behind: a winner would publish two generations; run $job once first"

a="$(gcloud run jobs execute "$job" "${gc[@]}" --async --format='value(metadata.name)')"
sleep 1
b="$(gcloud run jobs execute "$job" "${gc[@]}" --async --format='value(metadata.name)')"
echo "executions $a $b"
for x in "$a" "$b"; do
  until execution_json "$x" | jq -e '.status.completionTime != null' >/dev/null; do sleep 20; done
  execution_json "$x" >"$tmp/$x.json"
  jq -r '"\(.metadata.name): started \(.status.startTime), completed \(.status.completionTime), succeeded \(.status.succeededCount // 0), failed \(.status.failedCount // 0)"' "$tmp/$x.json"
done
jq -e -n --slurpfile a "$tmp/$a.json" --slurpfile b "$tmp/$b.json" \
  '$a[0].status.startTime < $b[0].status.completionTime and $b[0].status.startTime < $a[0].status.completionTime' \
  >/dev/null || inconclusive "the two executions did not overlap"

for x in "$a" "$b"; do
  wait_log "$x" '"msg":"published"|lost manifest race|nothing new' "$tmp/$x.log"
  echo "--- $x"
  grep -E '"msg":"published"|lost manifest race|nothing new|already exists' "$tmp/$x.log" || true
done
! grep -q 'nothing new' "$tmp/$a.log" "$tmp/$b.log" || inconclusive "a run found nothing new"

for x in "$a" "$b"; do
  check "$x succeeded" jq -e '(.status.succeededCount // 0) == 1' "$tmp/$x.json"
done
lost="$(cat "$tmp/$a.log" "$tmp/$b.log" | grep -c '"msg":"lost manifest race, exiting cleanly"' || true)"
won="$(cat "$tmp/$a.log" "$tmp/$b.log" | grep -c '"msg":"published"' || true)"
check "exactly one 'lost manifest race, exiting cleanly' line across the two ($lost)" test "$lost" = 1
check "exactly one 'published' line across the two ($won)" test "$won" = 1
gcloud storage cat "$manifest_url" >"$tmp/after.json"
now_gen="$(jq -r .current.gen "$tmp/after.json")"
check "manifest gen advanced by exactly 1 ($gen -> $now_gen)" test "$now_gen" = $((gen + 1))
check "the job's saved config has no RR_FAIL_AT" job_has_no_hook
check "the live service answers and /readyz is ready" service_ready
finish
