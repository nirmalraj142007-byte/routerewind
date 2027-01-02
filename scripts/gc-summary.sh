#!/usr/bin/env bash
# Every row of several `rrtool gcstudy` files, run by run, with the median
# (R47). Structures are matched by name, so runs may take them in any order.
#   scripts/gc-summary.sh <run1.txt> <run2.txt> ...
set -euo pipefail
[ $# -gt 0 ] || { echo "usage: scripts/gc-summary.sh <gcstudy file>..." >&2; exit 2; }

head -2 "$1"
echo "summary of $# runs of rrtool gcstudy, one process each; every run is listed, none is left out"
n=0
for f in "$@"; do
	n=$((n + 1))
	echo "run$n: $(basename "$f") (order: $(awk '/^\(1\) forced collections/ { print $(NF-2) " then " $(NF-1); exit }' "$f"))"
done
other="$(awk '/^\(1\) forced collections/ { print $(NF-2) == "rr" ? $(NF-1) : $(NF-2); exit }' "$1")" # what rr is compared with
echo "median: the middle run (the mean of the middle two if the count is even). The last line of a row pair is the ratio of the medians, $other / rr."
awk -v other="$other" '
	FNR == 1 { run++; section = "" }
	/^\([123]\) [^:]*  / && !/per second/ {
		section = $0; sub(/  +.*/, "", section)
		first = $(NF-2); second = $(NF-1)
		if (!(section in seen)) { seen[section] = 1; order[++rows] = section; head[rows] = 1 }
		next
	}
	/^$/ { section = ""; next }
	section != "" {
		name = substr($0, 1, 46); sub(/ +$/, "", name)
		split(substr($0, 47), v, " ")
		key = section SUBSEP name
		if (!(key in seen)) { seen[key] = 1; order[++rows] = key; label[rows] = name }
		val[key, first, run] = v[1]; val[key, second, run] = v[2]
	}
	function median(key, s,    i, j, t, a) {
		for (i = 1; i <= run; i++) a[i] = val[key, s, i] + 0
		for (i = 2; i <= run; i++) for (j = i; j > 1 && a[j-1] > a[j]; j--) { t = a[j]; a[j] = a[j-1]; a[j-1] = t }
		return run % 2 ? a[(run+1)/2] : (a[run/2] + a[run/2+1]) / 2
	}
	END {
		for (r = 1; r <= rows; r++) {
			key = order[r]
			if (head[r]) {
				printf "\n%-46s %-6s", key, "struct"
				for (i = 1; i <= run; i++) printf " %10s", "run" i
				printf " %10s\n", "median"
				continue
			}
			split("rr " other, s, " ")
			for (k = 1; k <= 2; k++) {
				printf "%-46s %-6s", k == 1 ? label[r] : "", s[k]
				for (i = 1; i <= run; i++) printf " %10s", val[key, s[k], i]
				m[k] = median(key, s[k])
				printf " %10.10g\n", m[k]
			}
			if (m[1] > 0) printf "%-46s %-6s %*s\n", "", "ratio", 11 * run + 10, sprintf("%.2fx", m[2] / m[1])
		}
	}' "$@"
