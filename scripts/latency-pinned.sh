#!/usr/bin/env bash
# DDR-2 latency series: one untimed-for-the-record warm-up run, then RUNS runs
# of `rrtool latency`, each pinned with taskset to CPUS with GOMAXPROCS=PROCS,
# and a summary of every run's rr and B0' p50/p99 with the median of rr's p99.
# Every run's file is kept, the warm-up's included.
#   SIZE=1d RUNS=5 CPUS=0-11 PROCS=12 RR_BENCH_DIR=... scripts/latency-pinned.sh
set -euo pipefail
cd "$(dirname "$0")/.."

size="${SIZE:-1d}"
runs="${RUNS:-5}"
cpus="${CPUS:-0-11}"
procs="${PROCS:-12}"
: "${RR_BENCH_DIR:?set RR_BENCH_DIR}"
date="$(date -u +%Y-%m-%d)"
out=results/raw/bench

bin="$(mktemp -d)/rrtool"
trap 'rm -rf "$(dirname "$bin")"' EXIT
go build -o "$bin" ./cmd/rrtool # built once, outside every timed run

run() {
	taskset -c "$cpus" env GOMAXPROCS="$procs" "$bin" latency -size "$size" -n 1000000 -label "$1" >/dev/null
}
run pinned-warmup
for i in $(seq 1 "$runs"); do
	run "pinned-run$i"
done

summary="$out/$date-latency-$size-pinned-summary-local.txt"
{
	head -1 "$out/$date-latency-$size-pinned-run1-local.txt"
	echo "DDR-2 latency series · size=$size · taskset -c $cpus · GOMAXPROCS=$procs · $runs runs after one warm-up run (pinned-warmup, kept, not counted)"
	echo "each run: rrtool latency -n 1000000, headline mix; p50/p99 in ns of 64-lookup batch means (method in each run's file)"
	echo
	printf '%-8s %10s %10s %10s %10s\n' run rr_p50 rr_p99 b0p_p50 b0p_p99
	for i in $(seq 1 "$runs"); do
		f="$out/$date-latency-$size-pinned-run$i-local.txt"
		awk -v run="run$i" '$1=="rr"{rp50=$4; rp99=$6} $1=="b0p"{bp50=$4; bp99=$6}
			END{printf "%-8s %10s %10s %10s %10s\n", run, rp50, rp99, bp50, bp99}' "$f"
	done
	echo
	for s in rr b0p; do
		for i in $(seq 1 "$runs"); do
			awk -v s="$s" '$1==s{print $6}' "$out/$date-latency-$size-pinned-run$i-local.txt"
		done | sort -g | awk -v s="$s" '{v[NR]=$1} END{printf "median p99 %s: %s ns (of %d runs)\n", s, v[int((NR+1)/2)], NR}'
	done
} >"$summary"
cat "$summary"
