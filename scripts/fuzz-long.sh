#!/usr/bin/env bash
# Long fuzz run for R51 (>= 1 CPU-hour per target before v1.0): every FuzzXxx
# target of the module, one after another, FUZZTIME (default 1h) each, with
# -parallel = GOMAXPROCS = nproc/2.
#
#   scripts/fuzz-long.sh                             # or, detached: scripts/long-run.sh
#   FUZZTIME=10s MIN_CPU_S=0 scripts/fuzz-long.sh FuzzLoad   # a short run of one target
#
# CPU time is measured, not computed from the settings: user + sys of `go test`
# and the workers it ran, from /usr/bin/time. A target that has less than
# MIN_CPU_S (default 3600) of it runs again until it has that much.
#
# What each target has done is saved after every run under $FUZZ_RAW/state/, so
# a restart skips the finished ones (for the same code) and keeps the CPU time
# already spent. The block of results/fuzz.md between the fuzz-long markers is
# rewritten after every target; raw logs go to results/raw/fuzz/, labelled
# local. Minimization uses Go's default budget (FUZZMINIMIZETIME, default 60s).
#
# A failure does not stop the run. Go writes the minimised input to the
# package's testdata/fuzz/<target>/; if the stack goes through GoBGP or bart,
# an "Upstream issue draft" is added to results/fuzz.md.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1

fuzztime="${FUZZTIME:-1h}"
minimizetime="${FUZZMINIMIZETIME:-60s}"
mincpu="${MIN_CPU_S:-3600}"
maxruns=6
workers=$(($(nproc) / 2))
((workers >= 1)) || workers=1
report="${FUZZ_REPORT:-results/fuzz.md}"
raw="${FUZZ_RAW:-results/raw/fuzz}"
begin='<!-- fuzz-long:begin -->'
end='<!-- fuzz-long:end -->'

mkdir -p "$raw/state"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

module="$(go list -m)"
cpu="$(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2 | sed 's/^ //')"
commit="$(git log -1 --format=%h -- '*.go' go.mod go.sum)"
git diff --quiet HEAD -- '*.go' go.mod go.sum || commit="$commit-dirty"

# "<package dir> <target>" per line.
grep -rEo --include='*_test.go' '^func Fuzz[A-Za-z0-9_]*' cmd internal bench 2>/dev/null |
	sed -E 's|/[^/]*:func | |' | sort -u >"$work/targets"
if (($# > 0)); then
	grep -wF -f <(printf '%s\n' "$@") "$work/targets" >"$work/chosen"
	mv "$work/chosen" "$work/targets"
fi
total="$(wc -l <"$work/targets")"
((total > 0)) || { echo "fuzz-long: no fuzz targets" >&2; exit 1; }
echo "fuzz-long: local · $total targets, $fuzztime each, -parallel=$workers · code commit $commit · pid $$ · $(date -u +%Y-%m-%dT%H:%M:%SZ)"

# A state file is shell assignments of one target's totals.
state() { echo "$raw/state/$1.state"; }

# load <target>: its saved totals if they are of this code, else zeroes.
load() {
	s_commit="" s_done=0 s_runs=0 s_wall=0 s_user=0 s_sys=0 s_execs=0 s_new=0 s_corpus="?" s_workers="?" s_result="" s_input="" s_logs=""
	# shellcheck disable=SC1090
	[[ -f "$(state "$1")" ]] && source "$(state "$1")"
	[[ "$s_commit" == "$commit" ]] || { s_commit="$commit" s_done=0 s_runs=0 s_wall=0 s_user=0 s_sys=0 s_execs=0 s_new=0 s_corpus="?" s_workers="?" s_result="" s_input="" s_logs=""; }
}

save() {
	local v
	for v in commit "done" runs wall user sys execs new corpus workers result input logs; do
		local name="s_$v"
		printf '%s=%q\n' "$name" "${!name}"
	done >"$(state "$1").tmp"
	sync "$(state "$1").tmp"
	mv "$(state "$1").tmp" "$(state "$1")"
}

hours() { awk -v s="$1" 'BEGIN { printf "%.3f", s / 3600 }'; }

render() (
	local dir name done_n=0 rows="" findings="" drafts=""
	while read -r dir name; do
		load "$name"
		((s_done)) || continue
		done_n=$((done_n + 1))
		rows+="$(printf '| `%s` | %s | %s | %d | %.0f s | **%s** | %s | %s | %s | %s | %s |' "$name" "$dir" "$s_workers" "$s_runs" "$s_wall" \
			"$(hours "$(awk -v a="$s_user" -v b="$s_sys" 'BEGIN { print a + b }')")" "$(hours "$s_user")" "$s_execs" "$s_corpus" "$s_new" "$s_result")"$'\n'
		if [[ "$s_result" == *FAIL* ]]; then
			findings+="- **$name** ($dir) failed. Failing input: \`${s_input:-none written}\`. Logs: \`${s_logs}\`."$'\n'
			[[ -f "$raw/state/$name.draft" ]] && drafts+="$(cat "$raw/state/$name.draft")"$'\n'
		fi
	done <"$work/targets"
	{
		echo "$begin"
		echo "## Long run of every target"
		echo
		echo "local · $cpu · nproc=$(nproc) · $(go version | cut -d' ' -f3,4) · code commit $commit"
		echo
		echo "\`scripts/fuzz-long.sh\`: FUZZTIME=$fuzztime per target, -parallel=$workers, GOMAXPROCS=$workers,"
		echo "-fuzzminimizetime=$minimizetime; $done_n of $total targets finished."
		echo
		echo "CPU-hours are measured: user + sys of \`go test\` and the fuzz workers it ran"
		echo "(/usr/bin/time), summed over a target's runs; a target under $(hours "$mincpu") CPU-h is run"
		echo "again. Workers is the number the engine reported it fuzzed with. Corpus entries"
		echo "is the engine's total at the end (seeds and inputs found by this and earlier runs)."
		echo
		echo "| Target | Package | Workers | Runs | Wall | CPU-hours | of which user | Executions | Corpus entries | New this campaign | Result |"
		echo "| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |"
		printf '%s' "$rows"
		echo
		echo "Raw logs: \`$raw/<target>-<UTC start>.log\`; totals: \`$raw/state/\`."
		echo
		echo "### Findings"
		echo
		if [[ -n "$findings" ]]; then
			printf '%s' "$findings"
		elif ((done_n == 0)); then
			echo "No target has finished yet."
		else
			echo "No crash, hang or failed check in the $done_n finished targets."
		fi
		printf '%s' "$drafts"
		echo "$end"
	} >"$work/block"
	if grep -qF "$begin" "$report" 2>/dev/null; then
		awk -v b="$begin" -v e="$end" -v f="$work/block" '
			$0 == b { while ((getline line < f) > 0) print line; skip = 1; next }
			$0 == e { skip = 0; next }
			!skip' "$report" >"$work/report"
	else
		{
			printf '# Fuzzing (R51)\n\n'
			cat "$work/block"
		} >"$work/report"
	fi
	cp "$work/report" "$report"
)

# hex.go prints each []byte or string argument of a Go fuzz corpus file as hex.
cat >"$work/hex.go" <<'GO'
package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

func main() {
	b, err := os.ReadFile(os.Args[1])
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		q := strings.TrimSuffix(line, ")")
		q = strings.TrimPrefix(strings.TrimPrefix(q, "[]byte("), "string(")
		if s, err := strconv.Unquote(q); err == nil && q != line {
			fmt.Printf("%x\n", s)
		} else if line != "" && !strings.HasPrefix(line, "go test fuzz ") {
			fmt.Println(line)
		}
	}
}
GO

# draft <target> <log> <failing input file>: an upstream issue draft, when the
# stack goes through GoBGP or bart.
draft() {
	local lib mod
	lib="$(grep -oE 'github\.com/(osrg/gobgp|gaissmai/bart)' "$2" | head -1)"
	[[ -n "$lib" ]] || return 0
	mod="$(go list -m all | awk -v l="$lib" 'index($1, l) == 1 { print $1; exit }')"
	{
		echo
		echo "### Upstream issue draft"
		echo
		echo "Title: crash in $lib on a malformed input (found by $1)"
		echo
		echo "Version: $(go list -m -f '{{.Path}} {{.Version}}' "$mod")"
		echo
		echo "Minimal input, hex (the fuzz argument as Go minimised it, from \`$3\`):"
		echo
		echo '```'
		go run "$work/hex.go" "$3" 2>&1
		echo '```'
		echo
		echo "Stack:"
		echo
		echo '```'
		sed -n '/^ *panic\|^ *fatal error\|goroutine [0-9]* \[/,+40p' "$2" | head -60
		echo '```'
	} >"$raw/state/$1.draft"
}

# fuzz <package> <target> <duration>: one measured run, added to the totals.
fuzz() {
	local pkg="$1" name="$2" duration="$3" log status user sys wall last
	log="$raw/$name-$(date -u +%Y%m%dT%H%M%SZ).log"
	{
		echo "# local · $cpu · nproc=$(nproc) · parallel=$workers · GOMAXPROCS=$workers"
		echo "# $(go version) · code commit $commit"
		echo "# go test -run='^\$' -fuzz='^$name\$' -fuzztime=$duration -fuzzminimizetime=$minimizetime -parallel=$workers $pkg"
		echo "# started $(date -u +%Y-%m-%dT%H:%M:%SZ)"
	} >"$log"
	# Build the instrumented test binary first, so compiling is not counted.
	go test -run='^$' -fuzz="^$name\$" -fuzztime=1x -parallel="$workers" "$pkg" >/dev/null 2>&1
	GOMAXPROCS=$workers /usr/bin/time -o "$work/time" -f '%U %S %e' \
		go test -run='^$' -fuzz="^$name\$" -fuzztime="$duration" -fuzzminimizetime="$minimizetime" \
		-parallel="$workers" -timeout=0 "$pkg" 2>&1 | tee -a "$log" |
		awk '/^fuzz: elapsed/ { if (++n % 20 != 1) next } { print; fflush() }' # a progress line a minute
	status=${PIPESTATUS[0]}
	# A run that was killed, not one that failed, counts for nothing: stop here
	# and let a restart run it again.
	if ((status != 0)) && ! grep -q '^--- FAIL' "$log"; then
		echo "fuzz-long: $name was interrupted (exit $status); not saved" >&2
		exit 1
	fi

	read -r user sys wall < <(tail -n 1 "$work/time")
	last="$(grep -E '^fuzz: elapsed: .*new interesting' "$log" | tail -n 1)"
	s_runs=$((s_runs + 1))
	s_user="$(awk -v a="$s_user" -v b="$user" 'BEGIN { print a + b }')"
	s_sys="$(awk -v a="$s_sys" -v b="$sys" 'BEGIN { print a + b }')"
	s_wall="$(awk -v a="$s_wall" -v b="$wall" 'BEGIN { print a + b }')"
	s_execs=$((s_execs + $(sed -nE 's/.* execs: ([0-9]+) .*/\1/p' <<<"${last:-execs: 0 }" | grep . || echo 0)))
	s_new=$((s_new + $(sed -nE 's/.* new interesting: ([0-9]+) .*/\1/p' <<<"$last" | grep . || echo 0)))
	s_corpus="$(sed -nE 's/.*\(total: ([0-9]+)\).*/\1/p' <<<"$last" | grep . || echo "$s_corpus")"
	s_workers="$(sed -nE 's/.*now fuzzing with ([0-9]+) workers.*/\1/p' "$log" | head -1 | grep . || echo "$s_workers")"
	s_logs="${s_logs:+$s_logs }$log"
	# The last run's rate, for the length of the next one.
	rate="$(awk -v u="$user" -v s="$sys" -v w="$wall" 'BEGIN { print (w > 0 ? (u + s) / w : 1) }')"
	{
		echo "# finished $(date -u +%Y-%m-%dT%H:%M:%SZ)"
		echo "# exit=$status cpu_user_s=$user cpu_sys_s=$sys wall_s=$wall workers=$s_workers"
		echo "# corpus files in the Go cache: $(find "$(go env GOCACHE)/fuzz/$module/${pkg#./}/$name" -type f 2>/dev/null | wc -l)"
	} >>"$log"
	if ((status != 0)); then
		local input
		input="$(sed -nE 's/.*Failing input written to (.*)/\1/p' "$log" | head -1)"
		s_result="**FAIL** (exit $status)" s_done=1
		if [[ -n "$input" ]]; then
			s_input="${pkg#./}/$input"
			draft "$name" "$log" "$s_input"
		fi
	fi
}

render
n=0
while read -r dir name; do
	n=$((n + 1))
	load "$name"
	if ((s_done)); then
		echo "==> [$n/$total] $name already done, skipped"
		continue
	fi
	rate=0
	duration="$fuzztime"
	while :; do
		have="$(awk -v a="$s_user" -v b="$s_sys" 'BEGIN { printf "%.0f", a + b }')"
		if ((s_runs > 0)); then
			if ((have >= mincpu)); then
				s_result="no failure" s_done=1
				break
			fi
			if ((s_runs >= maxruns)); then
				s_result="no failure, but only $(hours "$have") CPU-h after $s_runs runs" s_done=1
				break
			fi
			# The shortfall at the last run's rate, and a tenth more.
			duration="$(awk -v need="$((mincpu - have))" -v r="${rate:-0}" -v w="$workers" \
				'BEGIN { if (r <= 0) r = w / 2; d = int(1.1 * need / r) + 1; if (d < 60) d = 60; print d }')s"
		fi
		echo "==> $(date -u +%H:%M:%SZ) [$n/$total] ./$dir $name: run $((s_runs + 1)), $duration, $(hours "$have") CPU-h so far"
		fuzz "./$dir" "$name" "$duration" </dev/null
		((s_done)) && break
		save "$name"
	done
	save "$name"
	render
	echo "==> $name done: $s_result, $(hours "$(awk -v a="$s_user" -v b="$s_sys" 'BEGIN { print a + b }')") CPU-h over $s_runs run(s), corpus $s_corpus"
done <"$work/targets"
render

echo "fuzz-long: finished $(date -u +%Y-%m-%dT%H:%M:%SZ); report $report"
while read -r dir name; do
	load "$name"
	[[ "$s_result" == "no failure" ]] || exit 1
done <"$work/targets"
