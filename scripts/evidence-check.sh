#!/usr/bin/env bash
# Is there raw evidence for every item of the blueprint's spine (§0c, V1-V34)?
# Prints PRESENT or MISSING per item and exits 1 if any is missing.
#
# PRESENT says that the evidence exists, not that a target was met: the misses
# are listed at the end, each with the file that records it.
#
# A result of a run found invalid (scripts/final-run.sh leaves <file>.invalid
# beside it) does not count. Needs full git history for V33.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 2
shopt -s nullglob

bench=results/raw/bench
missing=0
gaps=()  # what the current item lacks
found="" # a file that satisfied it

# file <glob> [<regex>]: a valid, non-empty file matches, and holds the regex.
file() {
	local f ok=""
	for f in $1; do
		if [ ! -s "$f" ] || [ -e "$f.invalid" ]; then continue; fi
		if [ $# -lt 2 ] || grep -qE -- "$2" "$f"; then ok="$f"; fi
	done
	if [ -z "$ok" ]; then
		gaps+=("$1${2:+ (holding /$2/)}")
	else
		found="$ok"
	fi
}

# code <name>...: each test or fuzz target is in the code.
code() {
	local n
	for n in "$@"; do
		grep -rqE --include='*_test.go' "^func $n\(" cmd internal bench || gaps+=("$n in the code")
	done
}

# final <benchmark> <structures> <sizes>: the final run has at least 20 results
# of each in one valid file. A benchmark without structures passes "-".
final() {
	local b="$1" s d f n best short
	for s in $2; do
		short=""
		for d in $3; do
			best=0
			for f in "$bench"/*-final-local.txt "$bench"/*-final-r[0-9]*-local.txt; do
				[ ! -e "$f.invalid" ] || continue
				case "$f" in *-latency-* | *-enrich-* | *-machine-*) continue ;; esac
				n=$(grep -cE "^$b/(struct=$s/)?size=${d}d-[0-9]+[[:space:]]+[0-9]+[[:space:]]" "$f")
				if [ "$n" -gt "$best" ]; then best=$n found="$f"; fi
			done
			[ "$best" -ge 20 ] || short+=" ${d}d:$best"
		done
		[ -z "$short" ] || gaps+=("$bench/*-final-local.txt: $b $s, 20 runs per size (has$short)")
	done
}

# v <id> <what>: prints the item's row and starts the next.
v() {
	if [ ${#gaps[@]} -eq 0 ]; then
		printf '%-4s PRESENT  %-52s %s\n' "$1" "$2" "$found"
	else
		printf '%-4s MISSING  %s\n' "$1" "$2"
		printf '              needs %s\n' "${gaps[@]}"
		missing=$((missing + 1))
	fi
	gaps=() found=""
}

every="1 3 7 14 28"

file data/lock.json '"sha256"'
v V1 "RouteViews files, with SHA-256"
file 'results/raw/incident/*.json' '"start_delta_s"'
v V2 "incident start and end deltas"
file 'results/raw/incident/*.json' '"caida"'
v V3 "snapshot anchors, CAIDA's file included"
file 'results/raw/detector/incident-2018-*.json'
file 'results/raw/detector/triage-28d-local.json'
v V4 "blind detector run, 28-day triage"
code TestProp_DetectMatchesBrute TestBruteDetect TestAdversarialSlash8
file 'results/raw/detector/incident-2018-*.json'
v V5 "detector against brute force, adversarial /8"
final BenchmarkLookup b0p "$every"
for s in rr b0p b0map32 b0trie; do # audit A9: 20 interleaved rounds
	n=$(grep -chE "^BenchmarkLookup/struct=$s/size=28d-[0-9]+[[:space:]]+[0-9]+[[:space:]]" "$bench"/*-a9-28d-local.txt | sort -n | tail -1)
	[ "${n:-0}" -ge 20 ] || gaps+=("$bench/*-a9-28d-local.txt: 20 rounds of $s (has ${n:-0})")
	file 'results/raw/oracle/*-bench-28d-local.txt' "struct=$s .* mismatches=0\$"
done
file "$bench/*-latency-28d-a9-run5-local.txt" '^b0trie '
file 'results/raw/gc/*-a9-28d-local.txt' 'scannable heap'
v V6 "baseline B0' (final run) and two stronger ones (A9)"
final BenchmarkLookup "b2b-k1000 b2b-k10000 b2b-k100000 b2b-k1000000" "$every"
v V7 "baseline B2b at 4 values of k, final run"
final BenchmarkLookup b2 "1 3"
v V8 "baseline B2 at 1 and 3 days, final run"
file 'results/raw/staleness/*.json'
final BenchmarkLookup b3daily "$every"
v V9 "baseline B3, final run, and staleness"
final BenchmarkLookup rr 28
file "$bench/*-latency-28d-final*-local.txt" '^rr '
v V10 "lookup p50 and p99, 28 days"
file "$bench/*-latency-28d-final*-local.txt" 'bytes/event'
final BenchmarkLookup "rr b0p" "$every"
v V11 "bytes per event and index size"
file "$bench/*-enrich-28d-final*-local.txt" 'BenchmarkEnrich/size=28d/workers=8.*pairs/s'
v V12 "bulk enrichment, pairs/s"
file "$bench/*-latency-28d-final*-local.txt" 'E=[0-9]+ events'
file 'results/raw/fail/F1-*-manifest-before.json' '"changes_indexed"'
file 'results/raw/fail/F1-*-manifest-before.json' '"updates_processed"'
v V13 "window days, changes, updates (a manifest)"
file "$bench/queries-sha256.txt" 'seed=42'
file "$bench/*-final*-queries-sha256.txt" 'queries-28d.bin'
file results/oracle.txt 'n=[0-9]+'
final BenchmarkLookup rr "$every"
v V14 "20 runs per size, query files, oracle counts"
file 'results/raw/oracle/release-*-local.txt'
file results/oracle.txt 'mismatches='
v V15 "release oracle"
code TestProp_IndexMatchesOracle TestProp_MergeEqualsBuild TestProp_IncrementalEqualsFull TestProp_EndToEnd
v V16 "property tests, incremental = full (in the code)"
code FuzzReadRIB FuzzReadUpdates FuzzLoad FuzzLoadState FuzzEnrichRequest
file results/fuzz.md 'CPU-hours'
file 'results/raw/fuzz/*.log'
v V17 "fuzzing"
code TestPoller_SwapStress TestPoller_SwapOnTick TestShutdownSynctest
file 'results/raw/concurrency/*racestress*' 'race'
v V18 "race detector, swap stress, synctest"
file 'results/raw/replay/*.json'
v V19 "replay agreement"
final BenchmarkLookup "rr b0p b2b-k1000 b2b-k10000 b2b-k100000 b2b-k1000000 b3daily" "$every"
v V20 "scaling at 5 sizes"
file "$bench/*-final*-local.txt" '^BenchmarkLookup/struct=rr/size=28d.*allocs/op'
file "$bench/*-enrich-28d-final*-local.txt" 'allocs/op'
final BenchmarkDetect - "$every"
v V21 "allocations: lookup, bulk, detector"
file 'results/raw/gc/*final*' 'GC pause p99'
file 'results/raw/gc/*final-summary*' 'median'
file 'results/raw/gc/*-b0trie-28d-summary-local.txt' '^summary of 5 runs'
file 'results/raw/gc/*-b0trie-28d-summary-local.txt' '^.3. equal load'
v V22 "GC study against B0' (final run) and B0-trie"
file 'results/raw/coldstart/*-cloud.jsonl'
v V23 "cold starts by phase"
file 'results/raw/k6/*mixed*'
v V24 "load test with forced swaps"
code TestSlowFileBound
file 'results/raw/concurrency/*speedup*'
v V25 "decode speed-up, slow-file bound"
for i in 1 2 3 4 5 6; do
	file "results/raw/fail/F$i-*.log" '^RESULT: '
	v "V$((25 + i))" "failure test F$i"
done
file 'results/raw/fail/F7-*.log' '^RESULT: '
file 'results/raw/fail/F7-*-instances-cloud.png'
file 'results/raw/fail/F7-*-requests-cloud.png'
v V32 "failure test F7, with the two console charts"

# The predictions' first commit must come before the first commit of a result.
first() { git log --format=%H --diff-filter=A -- "$1" | tail -1; }
file results/PREDICTIONS.md
p="$(first results/PREDICTIONS.md)" b="$(first $bench)"
if [ -z "$p" ] || [ -z "$b" ] || [ "$p" = "$b" ] || ! git merge-base --is-ancestor "$p" "$b"; then
	gaps+=("results/PREDICTIONS.md committed before the first file of $bench")
fi
v V33 "predictions, committed before the first result"
file results/FAIRNESS.md '^## Circularity audit'
v V34 "circularity audit"

# miss <what> <file> <text that file must still hold>
miss() {
	if grep -qF -- "$3" "$2"; then
		printf '  %s\n      %s\n' "$1" "$2"
	else
		printf '  %s\n      %s NO LONGER SAYS "%s": check this entry\n' "$1" "$2" "$3"
	fi
}
echo
echo "Known misses: the evidence is present, and it says the target was not met"
miss "R32  Cloud Run request latency, point lookups: steady p99 40.74 ms (target 25), swap window 4.91x steady (target 1.5x). Met on handler time only" results/load.md "missed on Cloud Run request latency"
miss "R33  bulk of 10,000 pairs, server p99: 301.87 ms handler time (target 250)" results/load.md "**R33** (bulk p99 ≤ 250 ms): **MISSED**"
miss "R38  replay agreement at every dump: 3 of 336 dumps below 99.9% (99.96% overall)" results/replay.md "**At every dump (R38 as written): FAIL**"
miss "R61  F6 on Cloud Run: goroutines not back to baseline within 1 s (met locally)" results/raw/fail/F6-2026-12-28-cloud.log "FAIL: goroutines back to"
miss "P9   blind detector v1 on 2018: best hijack rank 2580 of 2861 (first reported as 2585 of 2866, erratum); bar 10" results/detector.md "**R = 2,580 of 2,861**"
miss "     ranking v2.3, held out: 2021 rank 4 (met), 2017 rank 25 (missed); bar 10" results/detector.md "v2.3 meets the bar on 1 of 2 held-out incidents"
miss "P10  hijack end: +402 s against 12:55 (predicted at most 300)" results/incident.md "**+402 s**"
miss "P14  decode speed-up: 2.75x at 4 workers (predicted 3x), 3.42x at 8 (predicted 5x)" results/raw/concurrency/2026-12-10-speedup-local.txt "3.42×"
miss "P15  daily snapshot differs on 0.57% of the query mix (predicted < 0.1%)" results/staleness.md "**0.5678%**"
miss "P1   events in 28 days: 4,085,727 (predicted 5-30M)" results/PREDICTIONS.md "**Missed:** E = 4,085,727"
miss "P3, P4, P7  memory, GC and B2 predictions, final run: 1.76x, 1.11x and 19.8x" results/PREDICTIONS.md "mark CPU is **1.11×** less"
miss "A9   rr against B0-trie: only 1.14x faster on the headline mix, no difference on misses" results/scaling.md "**335.9 ns (1.14×)**"
miss "A9   both expected times of the new baselines missed: 1.23x (expected 1.5-3x) and 1.14x (expected 0.85-1.05x)" results/PREDICTIONS.md "**Missed:** 1.14× slower"
miss "GC   prediction (b): 1.81x less mark CPU than B0-trie (expected 1.1-1.6x); pauses and throughput no better" results/gc.md "**It does not make anything faster.**"
miss "GC   pauses at equal load are longer for rr than for B0': p99 1.31 against 1.05 ms" results/gc.md "rr's pauses are longer than those of B0'"

echo
if [ "$missing" -gt 0 ]; then
	echo "evidence-check: $missing of 34 MISSING"
	exit 1
fi
echo "evidence-check: all 34 PRESENT"
