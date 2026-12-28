# shellcheck shell=bash
# Shared by the failure tests (scripts/fail/F*.sh); sourced, not run.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."

failures=0

pass() { printf 'PASS: %s\n' "$*"; }
fail() {
  printf 'FAIL: %s\n' "$*"
  failures=$((failures + 1))
}
die() {
  printf 'FAIL: %s\n' "$*"
  exit 1
}
# An attempt that could not test anything: not a pass.
inconclusive() {
  printf 'INCONCLUSIVE: %s\n' "$*"
  exit 3
}

# check DESCRIPTION COMMAND...: PASS when the command succeeds, else FAIL.
check() {
  local what=$1
  shift
  if "$@" >/dev/null; then pass "$what"; else fail "$what"; fi
}

# absent PATTERN FILE: no line of FILE matches the pattern.
absent() { ! grep -qiE -- "$1" "$2"; }

finish() {
  if ((failures > 0)); then
    printf 'RESULT: FAIL (%d assertion(s))\n' "$failures"
    exit 1
  fi
  printf 'RESULT: PASS\n'
}

# start_log TEST LABEL: everything from here on also goes to
# results/raw/fail/TEST-<UTC date>-LABEL.log (appended: every attempt stays).
start_log() {
  mkdir -p results/raw/fail
  log_file="results/raw/fail/$1-$(date -u +%Y-%m-%d)-$2.log"
  # -i: an interrupt must not kill the log before a script's cleanup is over.
  exec > >(tee -ia "$log_file") 2>&1
  tee_pid=$!
  printf '=== %s · %s · %s · tree %s ===\n' "$1" "$2" "$(date -u +%FT%TZ)" \
    "$(git rev-parse --short HEAD)$([[ -z "$(git status --porcelain --untracked-files=no)" ]] || printf -- '-dirty')"
}

# Called from each script's EXIT trap, last: lets tee write everything out.
end_log() {
  exec >&- 2>&-
  wait "$tee_pid" 2>/dev/null || true
}

# ---- Cloud (F1, F2, F4, F6, F7) ----

job=rr-ingest

load_cloud() {
  [[ -f .env.gcp ]] || die ".env.gcp not found"
  set -a
  # shellcheck source=/dev/null
  source .env.gcp
  set +a
  : "${PROJECT_ID:?}" "${REGION:?}" "${BUCKET:?}"
  gc=(--project="$PROJECT_ID" --region="$REGION")
  manifest_url="gs://${BUCKET}/prod/manifest.json"
}

# guard_schedule MINUTES: refuse to start a test that could still be running
# within 30 minutes of a scheduled ingest (05:30, 11:30, 17:30, 23:30 IST).
guard_schedule() {
  local now end start
  now=$(((10#$(date -u +%H) * 60 + 10#$(date -u +%M) + 330) % 1440)) # IST, minutes of the day
  end=$((now + $1))
  for start in 300 660 1020 1380; do
    if ((now < start + 60 && end > start)); then
      inconclusive "too close to the scheduled ingest: IST $(printf '%02d:%02d' $((now / 60)) $((now % 60))), this test can take $1 min"
    fi
  done
}

no_running_execution() {
  local running
  running="$(gcloud run jobs executions list --job="$job" "${gc[@]}" --format=json |
    jq -r '.[] | select(.status.completionTime == null) | .metadata.name')"
  [[ -z "$running" ]] || inconclusive "an execution of $job is already running: $running"
}

executions() {
  gcloud run jobs executions list --job="$job" "${gc[@]}" --format='value(metadata.name)' | sort
}

execution_json() { gcloud run jobs executions describe "$1" "${gc[@]}" --format=json; }

# The env var names an execution ran with.
execution_env() { execution_json "$1" | jq -r '.spec.template.spec.containers[0].env[].name'; }

job_has_no_hook() {
  local names
  names="$(gcloud run jobs describe "$job" "${gc[@]}" --format=json |
    jq -r '.spec.template.spec.template.spec.containers[0].env[].name')"
  grep -qx RR_JOB <<<"$names" && ! grep -qx RR_FAIL_AT <<<"$names"
}

manifest_generation() { gcloud storage objects describe "$manifest_url" --format=json | jq -r .generation; }

# save_manifest FILE: the live manifest into FILE; prints its object generation.
save_manifest() {
  local g
  g="$(manifest_generation)"
  gcloud storage cat "${manifest_url}#${g}" >"$1"
  printf '%s\n' "$g"
}

segment_objects() { gcloud storage ls "gs://${BUCKET}/segments/prod/" | sort; }
state_objects() { gcloud storage ls "gs://${BUCKET}/state/prod/" | sort; }

# execution_log NAME: its log messages (slog msg and attributes, or the text).
execution_log() {
  gcloud logging read \
    "resource.type=\"cloud_run_job\" AND resource.labels.job_name=\"$job\" AND labels.\"run.googleapis.com/execution_name\"=\"$1\"" \
    --project="$PROJECT_ID" --freshness=1d --order=asc --limit=2000 --format=json |
    jq -r '.[] | if .jsonPayload.msg then (.jsonPayload | tojson) else (.textPayload // empty) end'
}

# wait_log NAME PATTERN FILE: fetch NAME's log into FILE until it holds
# PATTERN (Cloud Logging lags by some seconds), then once more.
wait_log() {
  local i
  for i in $(seq 1 24); do
    execution_log "$1" >"$3"
    if grep -qE -- "$2" "$3"; then
      sleep 20
      execution_log "$1" >"$3"
      return 0
    fi
    sleep 10
  done
  printf 'no %s in the log of %s after %d reads\n' "$2" "$1" "$i"
}

# Epoch seconds where the published window ends, taken from the manifest FILE:
# the start of the last update file applied plus its 15 minutes.
window_end() { echo $(($(date -u -d "$(jq -r .input_cursor.time "$1")" +%s) + 900)); }

# update_published EPOCH: the archive has the update file starting then.
update_published() {
  curl -fsSI --max-time 30 -o /dev/null \
    "https://archive.routeviews.org/bgpdata/$(date -u -d "@$1" +%Y.%m)/UPDATES/updates.$(date -u -d "@$1" +%Y%m%d.%H%M).bz2"
}

# The live service answers and is ready.
service_ready() {
  local url
  url="$(gcloud run services describe rewind "${gc[@]}" --format='value(status.url)')"
  curl -fsS --max-time 60 -o /dev/null "$url/" && curl -fsS --max-time 60 "$url/readyz"
  printf '\n'
}

# ---- The live service (F4, F6, F7) ----

# load_service: service_url, and the admin token in admin, which is never
# printed. After load_cloud.
load_service() {
  service_url="$(gcloud run services describe rewind "${gc[@]}" --format='value(status.url)')"
  admin="$(gcloud secrets versions access latest --secret=rr-admin-token --project="$PROJECT_ID")"
  [[ -n "$service_url" && -n "$admin" ]] || die "no service URL or admin token"
}

# admin_curl ARGS...: curl with the token, which goes through a file
# descriptor so that it is on no command line.
admin_curl() { curl -sS --max-time 60 -H @<(printf 'Authorization: Bearer %s' "$admin") "$@"; }

# service_log FILTER: the service's log entries since $since (RFC 3339), which
# the script sets first.
since=""
service_log() {
  : "${since:?}"
  gcloud logging read \
    "resource.type=\"cloud_run_revision\" AND resource.labels.service_name=\"rewind\" AND timestamp>=\"$since\" AND $1" \
    --project="$PROJECT_ID" --order=asc --limit=5000 --format=json
}

# wait_service_log FILTER MIN FILE: FILE gets the entries once there are MIN of
# them (Cloud Logging lags by some seconds); 1 if they do not come.
wait_service_log() {
  local i
  for i in $(seq 1 30); do
    service_log "$1" >"$3"
    (($(jq length "$3") >= $2)) && return 0
    sleep 10
  done
  printf 'only %s log entries match %s after %d reads\n' "$(jq length "$3")" "$1" "$i"
  return 1
}
