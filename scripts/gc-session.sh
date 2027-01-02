#!/usr/bin/env bash
# The GC study of rr against B0-trie at 28 days, as registered in
# results/PREDICTIONS.md (addendum 2027-01-02 (b)): RUNS runs of
# `rrtool gcstudy`, one process each, the structure that goes first alternating.
#
#   GMODE="off (the operator)" setsid nohup scripts/gc-session.sh >/dev/null 2>&1 </dev/null &
#   tail data/bench/gc-session/run.log
#
# A run during which the laptop slept or left mains power is kept as -invalid
# and repeated, at most 3 times. No number is a reason to repeat. New files only.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1

size="${SIZE:-28d}"
runs="${RUNS:-5}"
dur="${DUR:-60s}"
out="${OUT:-results}/raw/gc"
state="${STATE:-data/bench/gc-session}" # gitignored
export PATH="/usr/local/go/bin:$PATH" GOPROXY=off
name="$out/$(date -u +%Y-%m-%d)-b0trie-$size"

mkdir -p "$state" "$out"
exec 8>"$state/lock"
flock -n 8 || { echo "gc-session: already running" >&2; exit 1; }
exec >>"$state/run.log" 2>&1 </dev/null
utc() { date -u +%Y-%m-%dT%H:%M:%SZ; }
say() { echo "gc-session: $(utc) $*"; }
stop() { say "STOPPED: $*"; exit 1; }
for f in "$name"-*; do [ ! -e "$f" ] || stop "$f exists"; done
git diff --quiet HEAD -- '*.go' go.mod go.sum scripts || [ -n "${SMOKE:-}" ] || stop "tracked code differs from HEAD"

mains() { cat /sys/class/power_supply/AC*/online; }
powershell() {
	local s got
	for s in "${WSL_INTEROP:-}" /run/WSL/1_interop /run/WSL/*_interop; do
		[ -S "$s" ] || continue
		got="$(WSL_INTEROP="$s" timeout 60 /mnt/c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe -NoProfile -Command "$1" </dev/null 2>/dev/null | tr -d '\r')"
		if [ -n "$got" ]; then echo "$got"; return 0; fi
	done
	return 1
}
# Windows' record since a time of sleep, resume, power source change, restart.
power_events() {
	powershell "\$ErrorActionPreference='SilentlyContinue'; 'log read'; Get-WinEvent -FilterHashtable @{LogName='System'; ProviderName='Microsoft-Windows-Kernel-Power','Microsoft-Windows-Power-Troubleshooter'; Id=1,41,42,105,107,109,506,507,524; StartTime=[DateTimeOffset]::FromUnixTimeSeconds($1).LocalDateTime} | ForEach-Object { '{0:yyyy-MM-ddTHH:mm:ssZ} id={1}' -f \$_.TimeCreated.ToUniversalTime(), \$_.Id }"
}
machine() {
	echo "--- machine at the $1 · $(utc) · commit $(git rev-parse HEAD)"
	"$state/rrtool" machine
	echo "mains=$(mains) battery=$(cat /sys/class/power_supply/BAT*/capacity 2>/dev/null)%"
	echo "windows power: $(powershell "powercfg /getactivescheme" | paste -sd' ')"
	echo "G-Mode: ${GMODE:-not recorded} (WSL cannot read it)"
	echo "load average: $(cat /proc/loadavg)"
	free -m
}

# run <i>: one gcstudy, until the machine stayed awake and on mains.
run() {
	local i="$1" order=rr,b0trie try began up0 why events tmp to
	[ $((i % 2)) -eq 1 ] || order=b0trie,rr
	to="$name-run$i-${order%,*}-first-local.txt"
	for try in 1 2 3 4; do
		sleep "${SETTLE:-30}" # let the last run's heat and memory settle
		began=$EPOCHSECONDS up0=$(cut -d. -f1 /proc/uptime) why=""
		[ "$(mains)" = 1 ] || why="not on mains at the start; "
		tmp="$(mktemp -d "$state/out.XXXXXX")" || stop "no temporary directory"
		"$state/rrtool" gcstudy -dir data/bench -size "$size" -struct "$order" -dur "$dur" -out "$tmp" >/dev/null || stop "run $i failed"
		[ "$(mains)" = 1 ] || why+="not on mains at the end; "
		[ $((EPOCHSECONDS - began - $(cut -d. -f1 /proc/uptime) + up0)) -le 30 ] || why+="the machine slept; "
		events="$(power_events "$began")"
		case "$events" in
		"log read") ;;
		"log read"*) why+="Windows: $(echo "$events" | tail -n +2 | head -5 | paste -sd' '); " ;;
		*) say "run $i: the Windows event log could not be read; the clock and mains checks stand alone" ;;
		esac
		if [ -z "$why" ]; then
			cp "$tmp"/raw/gc/*.txt "$to"
			files+=("$to")
			say "VALID run $i ($order), $((EPOCHSECONDS - began)) s"
			return
		fi
		say "INVALID run $i, try $try: $why"
		{ echo "# invalid: $why"; cat "$tmp"/raw/gc/*.txt; } >"$name-run$i-try$try-invalid-local.txt"
		while [ "$(mains)" != 1 ]; do sleep 60; done
	done
	stop "run $i was invalid 4 times"
}

say "session started, pid $$: $runs runs, $dur a phase, size $size"
go build -o "$state/rrtool" ./cmd/rrtool || stop "build failed"
grep -E '^[0-9a-f]{64}  ' results/raw/bench/queries-sha256.txt | (cd data/bench && sha256sum -c --quiet) || stop "an input differs from the recorded one"
machine start
files=()
for ((i = 1; i <= runs; i++)); do run "$i"; done
scripts/gc-summary.sh "${files[@]}" >"$name-summary-local.txt" || stop "no summary"
machine end
say "FINISHED"
cp "$state/run.log" "$name-session-local.log" # machine state and validity: evidence too
