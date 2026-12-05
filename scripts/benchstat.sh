#!/usr/bin/env bash
# Summarises a raw `make bench` file with benchstat: the whole file, then per
# size and benchmark a comparison of every structure against rr (the first
# column). Usage: scripts/benchstat.sh <raw.txt> <sizes, e.g. 1,3,7>
set -euo pipefail
cd "$(dirname "$0")/.."

raw="$1"
sizes="${2:-1,3,7}"

head -1 "$raw" # the machine header: local · CPU · RAM · Go · GOMAXPROCS
echo "benchstat of $raw: median over the -count runs, ± 95% confidence interval"
echo "rr memory (MB, bytes/event) is a pre-final design (no parent links / peer counts yet)"
echo
go tool benchstat "local=$raw"

for s in ${sizes//,/ }; do
	for b in Lookup LookupMiss Build; do
		case "$b" in
		Lookup) what="headline 70/20/10 mix" ;;
		LookupMiss) what="SUPPLEMENTARY miss-heavy mix (half misses), not the headline" ;;
		Build) what="build time" ;;
		esac
		echo
		echo "== Benchmark$b, size=${s}d, $what: each structure vs rr =="
		if ! grep -q "^Benchmark$b/struct=[^/]*/size=${s}d-" "$raw"; then
			echo "no results at size=${s}d (see the skip messages in $raw)"
			continue
		fi
		go tool benchstat -filter ".name:$b /size:${s}d" -col /struct "local=$raw"
	done
done
