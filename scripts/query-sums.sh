#!/usr/bin/env bash
# Records the seed and SHA-256 of every saved benchmark query file (and input)
# in RR_BENCH_DIR, so anyone can regenerate them with benchprep and verify.
#   scripts/query-sums.sh <RR_BENCH_DIR> <BENCH_FROM> > results/raw/bench/queries-sha256.txt
set -euo pipefail
cd "$(dirname "$0")/.."
dir="$1"
from="$2"

go run ./cmd/rrtool machine
echo "benchmark inputs in \$RR_BENCH_DIR (gitignored), written by rrtool benchprep"
echo "seed=42 · n=1000000 per mix · mixes: queries-<size>.bin = headline 70/20/10, queries-miss-<size>.bin = supplementary miss-heavy"
echo "first day=$from · peers=data/peers.json · collector=route-views2 · raw files pinned in data/lock.json"
echo "regenerate: go run ./cmd/rrtool benchprep -sizes <N> -from $from -out <dir> -force"
echo "verify:     grep -E '^[0-9a-f]{64}  ' results/raw/bench/queries-sha256.txt | (cd <dir> && sha256sum -c)"
echo
(cd "$dir" && sha256sum -- queries-*.bin input-*.gob)
