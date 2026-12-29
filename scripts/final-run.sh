#!/usr/bin/env bash
# The final controlled benchmark run (blueprint §10, Day 24; R31, R46-R48),
# unattended: one job after the other, on an otherwise idle laptop.
#
#   setsid nohup scripts/final-run.sh >/dev/null 2>&1 < /dev/null &
#   tail -n 25 data/bench/final-run/run.log                    # progress
#
# Jobs: bench (make bench, 5 sizes, -count=20), latency (28 days), gc1..gc5
# (gcstudy, the structure that goes first alternating) and enrich (bulk).
#
# Resumable: start it the same way after a stop. Finished jobs are skipped. A
# job is invalid if the laptop slept, changed power source or restarted while
# it ran, or if the job was killed or failed. Its files are kept, each with a
# <file>.invalid beside it that says why. After a sleep, a power change or a
# restart the job runs again under the next name (final-r2, ...); after a
# failure only when this script is started again. The number a job measured is
# never a reason to repeat it.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1

state=data/bench/final-run # gitignored
log=$state/run.log
raw=results/raw
mkdir -p "$state" $raw/bench $raw/gc
exec 8>"$state/lock"
flock -n 8 || { echo "final-run: already running" >&2; exit 1; }
exec >>"$log" 2>&1 </dev/null

export PATH="/usr/local/go/bin:$PATH" GOPROXY=off
inputs="$PWD/data/bench"
memlimit=5GiB # the Makefile's BENCH_MEMLIMIT, also for enrich
utc() { date -u +%Y-%m-%dT%H:%M:%SZ; }
say() { echo "final-run: $(utc) $*"; }

# One commit for the whole run: the code may not change between two jobs.
head="$(git rev-parse HEAD)"
if [ -e "$state/commit" ] && [ "$(cat "$state/commit")" != "$head" ]; then
	say "STOPPED: this run began on commit $(cat "$state/commit"), HEAD is $head"
	exit 1
fi
if ! git diff --quiet HEAD -- '*.go' go.mod go.sum Makefile scripts; then
	say "STOPPED: tracked code differs from HEAD"
	exit 1
fi
echo "$head" >"$state/commit"

# --- machine state ---

mains() {
	local f v=unknown
	for f in /sys/class/power_supply/AC*/online; do read -r v <"$f"; done
	echo "$v"
}

# powershell runs one command on Windows, or fails if it cannot. The interop
# socket of the shell that started this script may be gone by now.
powershell() {
	local s got exe=/mnt/c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe
	for s in "${WSL_INTEROP:-}" /run/WSL/1_interop /run/WSL/*_interop; do
		[ -S "$s" ] || continue
		# Judged by its output: it also exits 1 when there is no event to list.
		got="$(WSL_INTEROP="$s" timeout 60 "$exe" -NoProfile -Command "$1" </dev/null 2>/dev/null | tr -d '\r')"
		if [ -n "$got" ]; then
			echo "$got"
			return 0
		fi
	done
	return 1
}

# Windows' own record since a time: sleep, standby, resume, power source change,
# critical battery, unexpected restart. The first line says it could be read.
power_events() {
	powershell "\$ErrorActionPreference='SilentlyContinue'; 'log read'; Get-WinEvent -FilterHashtable @{LogName='System'; ProviderName='Microsoft-Windows-Kernel-Power','Microsoft-Windows-Power-Troubleshooter'; Id=1,41,42,105,107,109,506,507,524; StartTime=[DateTimeOffset]::FromUnixTimeSeconds($1).LocalDateTime} | ForEach-Object { '{0:yyyy-MM-ddTHH:mm:ssZ} id={1} {2}' -f \$_.TimeCreated.ToUniversalTime(), \$_.Id, (\$_.Message -split \"\`n\")[0] }"
}

# The machine at one end of a job: power, CPU, RAM, Go, commit, free memory.
machine() {
	echo "--- machine at the $1 of $2 · $(utc) · commit $head"
	"$state/rrtool" machine -out "$state/machine.tmp" >/dev/null && cat "$state/machine.tmp"
	echo "mains=$(mains) battery=$(cat /sys/class/power_supply/BAT*/status 2>/dev/null) $(cat /sys/class/power_supply/BAT*/capacity 2>/dev/null)%"
	echo "windows power: $(powershell "powercfg /getactivescheme; 'overlay on mains ' + (Get-ItemProperty 'HKLM:\\SYSTEM\\CurrentControlSet\\Control\\Power\\User\\PowerSchemes').ActiveOverlayAcPowerScheme" | paste -sd' ')"
	echo "G-Mode: ${GMODE:-not recorded} (what the operator set in GMODE; WSL cannot read it)"
	echo "load average: $(cat /proc/loadavg)"
	free -m
	echo "boot: $(cat /proc/sys/kernel/random/boot_id), up $(cut -d' ' -f1 /proc/uptime) s"
}

# Every 30 s, one line in $1 for a hole in the clock (the machine slept) or if
# it is not on mains. Shell builtins only: it starts no process.
watch_machine() {
	local last=$EPOCHSECONDS now ac f
	exec 7<> <(:)
	while :; do
		read -rt 30 -u 7
		now=$EPOCHSECONDS
		if [ $((now - last)) -gt 90 ]; then echo "the clock jumped: the machine slept" >>"$1"; fi
		for f in /sys/class/power_supply/AC*/online; do
			read -r ac <"$f"
			if [ "$ac" != 1 ]; then echo "not on mains during the job" >>"$1"; fi
		done
		last=$now
	done
}

# --- jobs ---

# names <label> <job> [run]: the raw files a job writes, one per line, its
# main file first.
names() {
	local b=$raw/bench/$day-$1
	case "$2" in
	bench) printf '%s\n' "$b-local.txt" "$b-benchstat.txt" "$b-machine-local.txt" "$b-queries-sha256.txt" ;;
	latency) echo "$raw/bench/$day-latency-28d-$1-local.txt" ;;
	enrich) echo "$raw/bench/$day-enrich-28d-$1-local.txt" ;;
	gc) echo "$raw/gc/$day-$1-run$3-$(gc_order "$3" | cut -d, -f1)-first-local.txt" ;;
	esac
}

gc_order() { if [ $(($1 % 2)) -eq 1 ]; then echo rr,b0p; else echo b0p,rr; fi; }

# job <label> <job> [run]: runs it.
job() {
	local label="$1" out tmp
	out="$(names "$@" | head -1)"
	case "$2" in
	bench) # -timeout 0 in the Makefile: no limit
		make bench SIZES=1,3,7,14,28 COUNT=20 LABEL="$label" BENCH_DATE="$day" BENCH_MEMLIMIT=$memlimit \
			BENCH_MACHINE="$raw/bench/$day-$label-machine-local.txt" BENCH_SUMS="$raw/bench/$day-$label-queries-sha256.txt"
		;;
	latency)
		tmp="$(mktemp -d "$state/out.XXXXXX")" &&
			"$state/rrtool" latency -dir "$inputs" -size 28d -n 1000000 -label "$label" -out "$tmp" >/dev/null &&
			mv -n "$tmp"/raw/bench/*.txt "$out"
		;;
	gc)
		tmp="$(mktemp -d "$state/out.XXXXXX")" &&
			"$state/rrtool" gcstudy -dir "$inputs" -size 28d -struct "$(gc_order "$3")" -dur 60s -out "$tmp" >/dev/null &&
			mv -n "$tmp"/raw/gc/*.txt "$out"
		;;
	enrich)
		GOMAXPROCS=8 "$state/rrtool" machine >"$out" &&
			echo "# BenchmarkEnrich: lookupAll, the function POST /v1/enrich calls, 10,000 pairs per op, no HTTP and no JSON; GOMAXPROCS=8; GOMEMLIMIT=$memlimit" >>"$out" &&
			GOMEMLIMIT=$memlimit RR_BENCH_DIR="$inputs" RR_BENCH_SIZES=28 go test -v -run='^$' -bench='^BenchmarkEnrich$' -benchmem -count=20 -cpu 8 -timeout 2h ./internal/api >>"$out"
		;;
	esac
}

invalid() { # id reason: marks the job's files
	local f
	say "INVALID $1: $2"
	while read -r f; do
		if [ -e "$f" ]; then echo "$(utc) invalid: $2" >"$f.invalid"; fi
	done <"$state/$1.files"
	mv "$state/$1.started" "$state/$1.stopped"
}

# run <job> [run]: runs a job until it is valid. Fails if the job fails.
run() {
	local id="$1${2:-}" try label began up0 rc trouble events watcher f
	[ ! -e "$state/$id.done" ] || { say "skip $id: done"; return 0; }
	if [ -e "$state/$id.started" ]; then
		invalid "$id" "the run stopped during this job (restart, power loss or kill)"
	fi
	while :; do
		try=$(($(cat "$state/$id.tries" 2>/dev/null || echo 0) + 1))
		if [ "$try" -gt 4 ]; then
			say "GAVE UP on $id after 4 attempts"
			return 1
		fi
		sleep 30 # let the last job's memory and heat settle
		day=$(date -u +%Y-%m-%d)
		label=final
		[ "$try" -eq 1 ] || label=final-r$try
		names "$label" "$@" >"$state/$id.files"
		while read -r f; do
			if [ -e "$f" ]; then
				say "$f exists and is not overwritten; $id not run"
				return 1
			fi
		done <"$state/$id.files"
		echo "$try" >"$state/$id.tries"
		utc >"$state/$id.started"
		trouble=$state/$id.trouble
		: >"$trouble"
		began=$EPOCHSECONDS up0=$(cut -d. -f1 /proc/uptime)
		say "START $id (label $label)"
		machine start "$id"
		[ "$(mains)" = 1 ] || echo "not on mains at the start" >>"$trouble"
		watch_machine "$trouble" 8>&- &
		watcher=$!
		job "$label" "$@" 8>&-
		rc=$?
		kill "$watcher"
		wait "$watcher" 2>/dev/null
		machine end "$id"
		if [ $((EPOCHSECONDS - began - $(cut -d. -f1 /proc/uptime) + up0)) -gt 30 ]; then
			echo "the wall clock ran longer than the machine: it slept" >>"$trouble"
		fi
		events="$(power_events "$began")"
		case "$events" in
		"log read") say "$id: Windows logged no sleep, power change or restart" ;;
		"log read"*) echo "Windows: $(echo "$events" | tail -n +2 | head -5 | paste -sd';')" >>"$trouble" ;;
		*) say "$id: the Windows event log could not be read; the clock and mains checks stand alone" ;;
		esac
		say "END $id exit=$rc after $((EPOCHSECONDS - began)) s"
		if [ "$rc" -ne 0 ]; then
			invalid "$id" "the job failed with exit $rc (see the run log)"
			return 1 # look at it before it runs again
		fi
		if [ ! -s "$trouble" ]; then
			mv "$state/$id.started" "$state/$id.done"
			say "VALID $id: $(paste -sd' ' "$state/$id.files")"
			return 0
		fi
		invalid "$id" "$(sort -u "$trouble" | paste -sd';')"
		while [ "$(mains)" != 1 ]; do sleep 60; done
	done
}

say "run started, pid $$, commit $head"
if ! go build -buildvcs=true -o "$state/rrtool" ./cmd/rrtool || ! go test -c -o /dev/null ./bench || ! go test -c -o /dev/null ./internal/api; then
	say "STOPPED: build failed"
	exit 1
fi
say "inputs against results/raw/bench/queries-sha256.txt (the Phase 19 record):"
if ! grep -E '^[0-9a-f]{64}  ' $raw/bench/queries-sha256.txt | (cd "$inputs" && sha256sum -c); then
	say "STOPPED: an input differs from the Phase 19 one"
	exit 1
fi
say "sizes are the first N days from 2026-11-07, not suffixes of the window as blueprint §10 says"

failed=0
run bench || failed=1
run latency || failed=1
for i in 1 2 3 4 5; do run gc "$i" || failed=1; done
run enrich || failed=1

# All five GC runs side by side, with medians.
if [ "$failed" -eq 0 ] && [ ! -e "$state/summary.done" ]; then
	out=$raw/gc/$(date -u +%Y-%m-%d)-final-summary-local.txt
	if [ ! -e "$out" ] && cat "$state"/gc[1-5].files | xargs scripts/gc-summary.sh >"$out"; then
		touch "$state/summary.done"
	else
		say "no GC summary: it failed, or $out exists"
		failed=1
	fi
fi
say "FINISHED, failed=$failed"
# The log is evidence too: machine state and validity of every job.
if [ "$failed" -eq 0 ]; then
	out=$raw/bench/$(date -u +%Y-%m-%d)-final-run-local.log
	[ -e "$out" ] || cp "$log" "$out"
fi
exit "$failed"
