#!/usr/bin/env bash
# Runs every FuzzXxx target under internal/ for FUZZTIME (default 30s) each.
set -euo pipefail
cd "$(dirname "$0")/.."

fuzztime="${FUZZTIME:-30s}"
found=0

while IFS=: read -r file name; do
	found=1
	pkg="./$(dirname "$file")"
	echo "==> $pkg $name ($fuzztime)"
	go test -run='^$' -fuzz="^${name}\$" -fuzztime="$fuzztime" "$pkg"
done < <(grep -rEo --include='*_test.go' '^func Fuzz[A-Za-z0-9_]*' internal/ 2>/dev/null \
	| sed -E 's/:func /:/' | sort -u)

if [ "$found" -eq 0 ]; then
	echo "fuzz-short: no fuzz targets under internal/ yet"
fi
