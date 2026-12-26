#!/usr/bin/env bash
# F1 (blueprint §10, R56): the ingest job dies after uploading the segment and
# state and before the manifest commit. Asserts: the manifest is untouched; the
# rerun over the same input publishes exactly the orphaned objects.
# Runs on the live Cloud Run job and bucket. RR_FAIL_AT is set on one execution
# only. Both executions get the same -upto, so that they read the same files.
# Exit status: 0 pass, 1 an assertion failed, 3 inconclusive (nothing tested).
# Usage: scripts/fail/F1.sh   (make fail-F1)
set -euo pipefail
# shellcheck source=scripts/fail/lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

start_log F1 cloud
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"; end_log' EXIT
load_cloud
guard_schedule 35
no_running_execution
job_has_no_hook || die "job $job has RR_FAIL_AT saved on it (or cannot be read)"

backup="results/raw/fail/F1-$(date -u +%Y%m%dT%H%M%SZ)-manifest-before.json"
objgen="$(save_manifest "$backup")"
gen="$(jq -r .current.gen "$backup")"
echo "before: manifest gen $gen, object generation $objgen, saved to $backup"

end="$(window_end "$backup")"
upto=$((($(date -u +%s) - 1800) / 900 * 900)) # at least 30 min old: published
((upto <= end + 6 * 3600)) || upto=$((end + 6 * 3600)) # one catch-up window
((upto > end)) || inconclusive "nothing new: the window ends at $(date -u -d "@$end" +%FT%TZ)"
update_published $((upto - 900)) || inconclusive "the archive does not have the last update file yet"
upto_rfc="$(date -u -d "@$upto" +%FT%TZ)"
args="incremental,-decoders=4,-upto=${upto_rfc}"
echo "both executions: --args=$args"

segment_objects >"$tmp/seg.before"
state_objects >"$tmp/state.before"

# ---- 1. the run that dies ----
executions >"$tmp/ex.before"
echo "executing with RR_FAIL_AT=after_segment_upload (this execution and its one retry should fail) ..."
status=0
gcloud run jobs execute "$job" "${gc[@]}" --args="$args" \
  --update-env-vars=RR_FAIL_AT=after_segment_upload --wait || status=$?
killed="$(comm -13 "$tmp/ex.before" <(executions))"
[[ "$(wc -w <<<"$killed")" == 1 ]] || die "want one new execution, got: ${killed:-none}"
echo "execution $killed"
check "the hooked execution failed (gcloud exit $status)" test "$status" -ne 0
check "$killed reports failed tasks and no success" \
  jq -e '(.status.failedCount // 0) > 0 and (.status.succeededCount // 0) == 0' <(execution_json "$killed")
check "$killed ran with RR_FAIL_AT" grep -qx RR_FAIL_AT <(execution_env "$killed")
wait_log "$killed" 'F1 hook: panicking before commit' "$tmp/killed.log"
grep -E 'F1 hook|already exists|^panic:' "$tmp/killed.log" || true
check "it panicked in the F1 hook, before the commit" grep -q 'F1 hook: panicking before commit' "$tmp/killed.log"
check "the job's saved config has no RR_FAIL_AT" job_has_no_hook

now_objgen="$(manifest_generation)"
check "manifest object generation unchanged ($now_objgen)" test "$now_objgen" = "$objgen"
gcloud storage cat "$manifest_url" >"$tmp/after-kill.json"
check "manifest gen unchanged ($gen)" test "$(jq -r .current.gen "$tmp/after-kill.json")" = "$gen"

new_seg="$(comm -13 "$tmp/seg.before" <(segment_objects))"
new_state="$(comm -13 "$tmp/state.before" <(state_objects))"
next=$((gen + 1))
printf 'orphan segment: %s\norphan state:   %s\n' "${new_seg:-none}" "${new_state:-none}"
check "exactly one new segment object, of gen $next" \
  grep -qxE "gs://${BUCKET}/segments/prod/gen-$(printf '%08d' "$next")-[0-9a-f]{12}\.rrwd" <<<"$new_seg"
check "exactly one new state object, of gen $next" \
  grep -qxE "gs://${BUCKET}/state/prod/state-gen-$(printf '%08d' "$next")-[0-9a-f]{12}\.bin" <<<"$new_state"
((failures == 0)) || die "stopping before the rerun; the manifest before the test is in $backup"
gcloud storage objects describe "$new_seg" --format=json >"$tmp/orphan.json"
orphan_objgen="$(jq -r .generation "$tmp/orphan.json")"
orphan_crc="$(jq -r .crc32c_hash "$tmp/orphan.json" | base64 -d | od -An -tu4 --endian=big | tr -d ' ')"
echo "orphan segment object generation $orphan_objgen, crc32c $orphan_crc"

# ---- 2. the rerun, without the hook ----
executions >"$tmp/ex.before"
echo "rerunning without the hook ..."
status=0
gcloud run jobs execute "$job" "${gc[@]}" --args="$args" --wait || status=$?
rerun="$(comm -13 "$tmp/ex.before" <(executions))"
[[ "$(wc -w <<<"$rerun")" == 1 ]] || die "want one new execution, got: ${rerun:-none}"
echo "execution $rerun"
check "the rerun succeeded" test "$status" -eq 0
execution_env "$rerun" >"$tmp/rerun.env"
check "$rerun ran without RR_FAIL_AT" absent '^RR_FAIL_AT$' "$tmp/rerun.env"
wait_log "$rerun" '"msg":"published"' "$tmp/rerun.log"
grep -E 'already exists|"msg":"published"|lost manifest race|garbage' "$tmp/rerun.log" || true

after="$tmp/after.json"
gcloud storage cat "$manifest_url" >"$after"
check "manifest gen is previous + 1 ($next)" test "$(jq -r .current.gen "$after")" = "$next"
check "manifest names the orphan segment (same hash)" \
  test "gs://${BUCKET}/$(jq -r .current.segment "$after")" = "$new_seg"
check "manifest names the orphan state" test "gs://${BUCKET}/$(jq -r .current.state "$after")" = "$new_state"
check "the orphan segment was reused, not rewritten (object generation $orphan_objgen)" \
  test "$(gcloud storage objects describe "$new_seg" --format=json | jq -r .generation)" = "$orphan_objgen"
check "the manifest's segment_crc is the orphan's crc32c" \
  test "$(jq -r .current.segment_crc "$after")" = "$orphan_crc"
reused() { # OBJECT LOG: the run found OBJECT there with the bytes it would write
  grep -F '"msg":"object already exists with the same bytes"' "$2" | grep -qF "\"object\":\"$1\""
}
check "the rerun found the segment already there with the same bytes" \
  reused "${new_seg#"gs://${BUCKET}/"}" "$tmp/rerun.log"

# Unreferenced segments of the current generation or later.
jq -r '[.current.segment] + [.previous[].segment] | .[]' "$after" | sed "s|^|gs://${BUCKET}/|" | sort >"$tmp/named"
unreferenced="$(comm -23 <(segment_objects | grep -E '/gen-[0-9]{8}-') "$tmp/named")"
newer="$(awk -F'/gen-' -v cur="$next" 'NF > 1 && substr($2, 1, 8) + 0 >= cur' <<<"$unreferenced")"
echo "unreferenced generation segments: ${unreferenced:-none}"
check "no unreferenced segment newer than the manifest's current" test -z "$newer"
check "the job's saved config still has no RR_FAIL_AT" job_has_no_hook
check "the live service answers and /readyz is ready" service_ready
finish
