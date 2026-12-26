#!/usr/bin/env bash
# F3 (blueprint §10, R58, R22): a truncated and a corrupt MRT file. On a copy
# of one pinned day, one update file is cut at a random byte and 64 random
# bytes are flipped in another; then a full ingest into a temporary directory
# store and a server over it. Asserts: the ingest exits 0 and counts the
# errors, no panic, a coverage gap over each damaged file's 15 minutes, and a
# lookup inside it answers gap: true. Local; data/raw is only read.
# Env: SEED (default 20261226), DAY (default 2026-11-07), PORT (default 18080).
# Usage: scripts/fail/F3.sh   (make fail-F3; needs `make fetch-pinned`)
set -euo pipefail
# shellcheck source=scripts/fail/lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

start_log F3 local
seed="${SEED:-20261226}"
day="${DAY:-2026-11-07}"
port="${PORT:-18080}"
collector=route-views2
month="$(date -u -d "$day" +%Y.%m)"
stamp="$(date -u -d "$day" +%Y%m%d)"
src="data/raw/$collector/$month"

# On disk, not /tmp: that may be a RAM disk, and a day of data is large.
tmp="$(mktemp -d /var/tmp/rr-f3.XXXXXX)"
server_pid=""
cleanup() {
  if [[ -n "$server_pid" ]]; then
    kill "$server_pid" 2>/dev/null || true
    wait "$server_pid" 2>/dev/null || true
  fi
  rm -rf "$tmp"
  end_log
}
trap cleanup EXIT

mkdir -p "$tmp/raw/$collector/$month/RIBS" "$tmp/raw/$collector/$month/UPDATES"
cp "$src/RIBS/rib.$stamp."* "$tmp/raw/$collector/$month/RIBS/"
cp "$src/UPDATES/updates.$stamp."* "$tmp/raw/$collector/$month/UPDATES/"
updates=("$tmp/raw/$collector/$month/UPDATES/updates.$stamp."*)
n=${#updates[@]}
((n == 96)) || die "want 96 update files of $day, found $n"

# The choices come from bash's RANDOM seeded with SEED. (Never read RANDOM in
# a subshell: the parent's sequence would not advance.)
RANDOM=$seed
i=$((RANDOM % n))
j=$((RANDOM % n))
while ((j >= i - 1 && j <= i + 1)); do j=$((RANDOM % n)); done # two separate gaps
cut_file="${updates[$i]}"
flip_file="${updates[$j]}"
echo "seed $seed, day $day, $n update files"
originals=("$src/UPDATES/$(basename "$cut_file")" "$src/UPDATES/$(basename "$flip_file")")
sums_before="$(sha256sum "${originals[@]}")"

size=$(stat -c %s "$cut_file")
at=$((1 + (RANDOM * 32768 + RANDOM) % (size - 1)))
truncate -s "$at" "$cut_file"
echo "truncated $(basename "$cut_file") from $size to $at bytes"

size=$(stat -c %s "$flip_file")
declare -A flipped=()
while ((${#flipped[@]} < 64)); do
  off=$(((RANDOM * 32768 + RANDOM) % size))
  [[ -z "${flipped[$off]:-}" ]] || continue
  flipped[$off]=1
  byte="$(od -An -tu1 -j "$off" -N 1 "$flip_file" | tr -d ' ')"
  printf '%b' "\\0$(printf '%o' $((byte ^ 255)))" | dd of="$flip_file" bs=1 seek="$off" conv=notrunc status=none
done
echo "flipped 64 bytes of $(basename "$flip_file") ($size bytes)"
check "64 bytes of the corrupt copy differ from the original" \
  test "$({ cmp -l "${originals[1]}" "$flip_file" || true; } | wc -l)" -eq 64
check "data/raw is unchanged" test "$(sha256sum "${originals[@]}")" = "$sums_before"

export RR_STORE=dir RR_DIR="$tmp/store" RR_PREFIX=local
echo "go run ./cmd/ingest full over $day ..."
status=0
go run ./cmd/ingest full -root "$tmp/raw" -peers data/peers.json \
  -from "${day}T00:00:00Z" -to "$(date -u -d "$day + 1 day" +%F)T00:00:00Z" \
  >"$tmp/result.json" 2>"$tmp/ingest.log" || status=$?
grep -E 'coverage gap|damaged|truncated|corrupt|failed to decode|"level":"ERROR"|^panic' "$tmp/ingest.log" || true
cat "$tmp/result.json"
check "ingest exited 0 (got $status)" test "$status" -eq 0
check "no panic in the log" absent '\bpanic|goroutine [0-9]+ \[' "$tmp/ingest.log"
((status == 0)) || die "the ingest failed: $(grep '"level":"ERROR"' "$tmp/ingest.log" | tail -n 1)"
check "decoder error count > 0 ($(jq -r .decode_errors "$tmp/result.json"))" \
  jq -e '.decode_errors > 0' "$tmp/result.json"

# A file's start, in epoch seconds, from its name.
file_start() {
  local hm=${1%.bz2}
  hm=${hm##*.}
  date -u -d "${day}T${hm:0:2}:${hm:2:2}:00Z" +%s
}

# gap_logged START: a logged coverage gap holds [START, START+900).
gap_logged() {
  local from to
  while read -r from to; do
    if (($(date -u -d "$from" +%s) <= $1 && $(date -u -d "$to" +%s) >= $1 + 900)); then
      echo "gap [$from, $to)"
      return 0
    fi
  done < <(jq -r 'select(.msg == "coverage gap") | "\(.from) \(.to)"' "$tmp/ingest.log")
  return 1
}

go build -o "$tmp/server" ./cmd/server
PORT="$port" RR_POLL_INTERVAL=1m "$tmp/server" >"$tmp/server.log" 2>&1 &
server_pid=$!
for _ in $(seq 1 60); do
  curl -fsS -o /dev/null "http://localhost:$port/readyz" 2>/dev/null && break
  kill -0 "$server_pid" 2>/dev/null || die "the server exited: $(tail -n 3 "$tmp/server.log")"
  sleep 1
done

lookup_gap() { # epoch -> true or false
  curl -fsS "http://localhost:$port/v1/lookup?ip=8.8.8.8&t=$(date -u -d "@$1" +%FT%TZ)" | jq -r .gap
}

for f in "$cut_file" "$flip_file"; do
  name="$(basename "$f")"
  start="$(file_start "$name")"
  if gap="$(gap_logged "$start")"; then
    pass "$name: $gap covers its 15 minutes"
  else
    fail "$name: no coverage gap over its 15 minutes"
  fi
  # shellcheck disable=SC2016 # $f and .file are jq's, not the shell's
  check "$name: read a second time before being written off" \
    jq -e -n --arg f "$name" 'any(inputs; .msg == "damaged update file downloaded again" and (.file | endswith($f)) and .still_damaged)' "$tmp/ingest.log"
  for off in 0 450 899; do
    t="$(date -u -d "@$((start + off))" +%FT%TZ)"
    check "$name: lookup at $t answers gap:true" test "$(lookup_gap $((start + off)))" = true
  done
done
# A control: an intact file away from both.
k=$(((i + 2) % n))
while ((k >= j - 1 && k <= j + 1)) || ((k >= i - 1 && k <= i + 1)); do k=$(((k + 1) % n)); done
start="$(file_start "$(basename "${updates[$k]}")")"
check "a lookup inside intact $(basename "${updates[$k]}") answers gap:false" \
  test "$(lookup_gap $((start + 450)))" = false
finish
