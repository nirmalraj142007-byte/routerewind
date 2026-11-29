#!/usr/bin/env bash
# Runs every FuzzXxx target under internal/ for FUZZTIME (default 30s) each.
set -euo pipefail
cd "$(dirname "$0")/.."

fuzztime="${FUZZTIME:-30s}"
# Bound minimization of new inputs by count. Go's default (60s) exceeds a
# short run, and minimizing a kilobyte input is roughly quadratic: with the
# default, FuzzReadRIB spent a whole 30 s CI run minimizing after 38 execs.
# Long local runs (R51) should leave this at Go's default: FUZZMINIMIZETIME=60s.
minimizetime="${FUZZMINIMIZETIME:-5000x}"
found=0

while IFS=: read -r file name; do
	found=1
	pkg="./$(dirname "$file")"
	echo "==> $pkg $name ($fuzztime, minimize $minimizetime)"
	go test -run='^$' -fuzz="^${name}\$" -fuzztime="$fuzztime" -fuzzminimizetime="$minimizetime" "$pkg"
done < <(grep -rEo --include='*_test.go' '^func Fuzz[A-Za-z0-9_]*' internal/ 2>/dev/null \
	| sed -E 's/:func /:/' | sort -u)

if [ "$found" -eq 0 ]; then
	echo "fuzz-short: no fuzz targets under internal/ yet"
fi
