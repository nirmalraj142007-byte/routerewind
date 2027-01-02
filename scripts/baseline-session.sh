#!/usr/bin/env bash
# One interleaved session for audit A9: rr, B0', B0-map32 and B0-trie at 28
# days, as registered in results/PREDICTIONS.md (addendum 2027-01-02).
#
#   GMODE="off (the operator)" setsid nohup scripts/baseline-session.sh >/dev/null 2>&1 </dev/null &
#   tail data/bench/baseline-session/run.log
#
# 1. ROUNDS rounds of BenchmarkLookup and BenchmarkLookupMiss. A round is a
#    fresh process that builds and times each structure once; the order rotates,
#    so a slow spell or a warm CPU does not always meet the same structure.
# 2. RUNS runs of `rrtool latency` on each mix, rotated the same way.
# 3. One `rrtool gcstudy` of all four.
# A round or run during which the laptop slept or left mains power is kept in an
# -invalid file and repeated, at most 3 times. No number is a reason to repeat.
# New files only: it stops if one of its files exists.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1

size="${SIZE:-28d}"
rounds="${ROUNDS:-20}"
runs="${RUNS:-5}"
label="${LABEL:-a9}"
out="${OUT:-results}"
state="${STATE:-data/bench/baseline-session}" # gitignored
export PATH="/usr/local/go/bin:$PATH" GOPROXY=off GOMEMLIMIT=5GiB # the Makefile's BENCH_MEMLIMIT
inputs="$PWD/data/bench"
day="$(date -u +%Y-%m-%d)"
structs=(rr b0p b0map32 b0trie)

mkdir -p "$state" "$out/raw/bench" "$out/raw/gc"
state="$(realpath "$state")"
exec 8>"$state/lock"
flock -n 8 || { echo "baseline-session: already running" >&2; exit 1; }
exec >>"$state/run.log" 2>&1 </dev/null
utc() { date -u +%Y-%m-%dT%H:%M:%SZ; }
say() { echo "baseline-session: $(utc) $*"; }
stop() { say "STOPPED: $*"; exit 1; }

bench_out="$out/raw/bench/$day-$label-$size-local.txt"
log_out="$out/raw/bench/$day-$label-$size-session-local.log"
gc_out="$out/raw/gc/$day-$label-$size-local.txt"
latency_out() { echo "$out/raw/bench/$day-latency$1-$size-$label-run$2-local.txt"; } # as rrtool names it
for f in "$bench_out" "$log_out" "$gc_out" "$(latency_out "" 1)" "$(latency_out -miss 1)"; do
	[ ! -e "$f" ] || stop "$f exists"
done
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
	echo "windows power: $(powershell "powercfg /getactivescheme; 'overlay on mains ' + (Get-ItemProperty 'HKLM:\\SYSTEM\\CurrentControlSet\\Control\\Power\\User\\PowerSchemes').ActiveOverlayAcPowerScheme" | paste -sd' ')"
	echo "G-Mode: ${GMODE:-not recorded} (WSL cannot read it)"
	echo "load average: $(cat /proc/loadavg)"
	free -m
}
# order <i>: the structures, comma-separated, starting with the i-th.
order() {
	local k n=${#structs[@]} o=()
	for ((k = 0; k < n; k++)); do o+=("${structs[$((($1 - 1 + k) % n))]}"); done
	local IFS=,
	echo "${o[*]}"
}

# valid <name> <output> <command...>: runs the command, its standard output to
# <output>.part, until the machine stayed awake and on mains; then <output> has it.
valid() {
	local name="$1" to="$2" try began up0 why events
	shift 2
	for try in 1 2 3 4; do
		began=$EPOCHSECONDS up0=$(cut -d. -f1 /proc/uptime) why=""
		[ "$(mains)" = 1 ] || why="not on mains at the start; "
		"$@" >"$to.part" || stop "$name failed"
		[ "$(mains)" = 1 ] || why+="not on mains at the end; "
		[ $((EPOCHSECONDS - began - $(cut -d. -f1 /proc/uptime) + up0)) -le 30 ] || why+="the machine slept; "
		events="$(power_events "$began")"
		case "$events" in
		"log read") ;;
		"log read"*) why+="Windows: $(echo "$events" | tail -n +2 | head -5 | paste -sd' '); " ;;
		*) say "$name: the Windows event log could not be read; the clock and mains checks stand alone" ;;
		esac
		if [ -z "$why" ]; then
			mv "$to.part" "$to"
			say "VALID $name, $((EPOCHSECONDS - began)) s"
			return
		fi
		say "INVALID $name, try $try: $why"
		{ echo "# invalid: $why"; cat "$to.part"; } >"$out/raw/bench/$day-$label-$size-$name-try$try-invalid-local.txt"
		while [ "$(mains)" != 1 ]; do sleep 60; done
	done
	stop "$name was invalid 4 times"
}

round() {
	(cd bench && RR_BENCH_STRUCTS="$1" RR_BENCH_DIR="$inputs" RR_BENCH_SIZES="${size%d}" \
		"$state/bench.test" -test.run='^$' -test.bench=Lookup -test.benchmem -test.count=1 -test.timeout=0)
}
latency() { # mix order label
	local tmp
	tmp="$(mktemp -d "$state/out.XXXXXX")" &&
		"$state/rrtool" latency -dir "$inputs" -size "$size" -mix "$1" -struct "$2" -label "$3" -n 1000000 -out "$tmp"
}
gc() {
	local tmp
	tmp="$(mktemp -d "$state/out.XXXXXX")" &&
		GOMEMLIMIT=off "$state/rrtool" gcstudy -dir "$inputs" -size "$size" -struct "$(order 1)" -dur 20s -rate 0 -out "$tmp"
}

say "session started, pid $$: $rounds rounds, $runs latency runs per mix, size $size"
if ! go build -o "$state/rrtool" ./cmd/rrtool || ! go test -c -o "$state/bench.test" ./bench; then stop "build failed"; fi
grep -E '^[0-9a-f]{64}  ' results/raw/bench/queries-sha256.txt | (cd "$inputs" && sha256sum -c --quiet) || stop "an input differs from the recorded one"
say "inputs match results/raw/bench/queries-sha256.txt"
sleep "${SETTLE:-60}" # let the build's heat and memory settle
machine start

"$state/rrtool" machine | sed 's/^/# /' >"$state/bench.txt"
for ((i = 1; i <= rounds; i++)); do
	valid "round$i" "$state/round.txt" round "$(order "$i")"
	{ echo "# round $i of $rounds · $(utc) · order $(order "$i")"; cat "$state/round.txt"; } >>"$state/bench.txt"
done
mv -n "$state/bench.txt" "$bench_out"
say "wrote $bench_out"
for mix in headline miss; do
	suffix=""
	[ "$mix" = headline ] || suffix=-miss
	for ((i = 1; i <= runs; i++)); do
		valid "latency$suffix-run$i" "$state/latency.txt" latency "$mix" "$(order "$i")" "$label-run$i"
		mv -n "$state/latency.txt" "$(latency_out "$suffix" "$i")"
	done
done
valid gc "$state/gc.txt" gc
mv -n "$state/gc.txt" "$gc_out"
machine end
say "FINISHED"
cp "$state/run.log" "$log_out" # machine state and validity: evidence too
