#!/usr/bin/env bash
# The unattended release evidence: the release oracle, then the long fuzzing,
# one after the other. It needs no network.
#
#   setsid nohup scripts/long-run.sh >/dev/null 2>&1 < /dev/null &
#   tail -f results/raw/long-run-local.log                          # progress
#
# After a power cut or a stop, start it the same way: finished oracle windows
# and fuzz targets are skipped. FUZZTIME (default 15m) is per target.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1

log=results/raw/long-run-local.log
exec 9>"/tmp/routerewind-long-run.lock"
flock -n 9 || { echo "long-run: already running" >&2; exit 1; }
mkdir -p results/raw
exec >>"$log" 2>&1
export GOPROXY=off # offline: every module is in the cache already

echo "long-run: started $(date -u +%Y-%m-%dT%H:%M:%SZ) · pid $$"
scripts/release-oracle.sh
oracle=$?
FUZZTIME="${FUZZTIME:-15m}" scripts/fuzz-long.sh
fuzz=$?
echo "long-run: finished $(date -u +%Y-%m-%dT%H:%M:%SZ) · oracle exit=$oracle · fuzz exit=$fuzz"
exit $((oracle | fuzz))
