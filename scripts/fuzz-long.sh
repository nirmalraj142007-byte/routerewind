#!/usr/bin/env bash
# Long fuzz run for R51 (>= 1 CPU-hour per target before v1.0).
#
#   scripts/fuzz-long.sh <pkg> <FuzzTarget> [duration] [workers]
#   scripts/fuzz-long.sh ./internal/mrt FuzzReadRIB 7m 12
#
# Minimization uses Go's default budget (FUZZMINIMIZETIME, default 60s).
# CPU time is measured, not estimated: user + sys of `go test` and all its
# descendants (coordinator and fuzz workers), from /usr/bin/time. The raw log
# goes to results/raw/fuzz/<target>-<UTC timestamp>.log, labelled local.
set -euo pipefail
cd "$(dirname "$0")/.."

pkg="${1:?package, e.g. ./internal/mrt}"
target="${2:?fuzz target, e.g. FuzzReadRIB}"
duration="${3:-7m}"
workers="${4:-$(nproc)}"
minimizetime="${FUZZMINIMIZETIME:-60s}"

stamp="$(date -u +%Y%m%dT%H%M%SZ)"
mkdir -p results/raw/fuzz
log="results/raw/fuzz/${target}-${stamp}.log"
cpu="$(grep -m1 'model name' /proc/cpuinfo 2>/dev/null | cut -d: -f2 | sed 's/^ //' || echo unknown)"

# Build first so compilation is not counted in the fuzzing CPU time.
go test -c -o /dev/null "$pkg"

{
	echo "# local · ${cpu} · nproc=$(nproc) · workers=${workers}"
	echo "# $(go version) · commit $(git rev-parse --short HEAD)$(git diff --quiet || echo '-dirty')"
	echo "# go test -run='^\$' -fuzz='^${target}\$' -fuzztime=${duration} -fuzzminimizetime=${minimizetime} -parallel=${workers} ${pkg}"
	echo "# started $(date -u +%Y-%m-%dT%H:%M:%SZ)"
} >"$log"

set +e
/usr/bin/time -f "# cpu_user_s=%U cpu_sys_s=%S wall_s=%e max_rss_kb=%M exit=%x" -a -o "$log.time" \
	go test -run='^$' -fuzz="^${target}\$" -fuzztime="$duration" -fuzzminimizetime="$minimizetime" \
	-parallel="$workers" "$pkg" >>"$log" 2>&1
status=$?
set -e

echo "# finished $(date -u +%Y-%m-%dT%H:%M:%SZ)" >>"$log"
cat "$log.time" >>"$log"
rm -f "$log.time"
cpu_line="$(awk '/^# cpu_user_s=/ { split($2,u,"="); split($3,s,"="); printf "# cpu_hours=%.3f\n", (u[2]+s[2])/3600 }' "$log")"
printf '%s\n' "$cpu_line" >>"$log"
tail -n 8 "$log"
echo "log: $log"
exit "$status"
