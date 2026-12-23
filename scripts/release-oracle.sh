#!/usr/bin/env bash
# Release run of the differential oracle (R37): >= 100,000 queries on the whole
# pinned window and 10M on four 1-day windows of it, batched oracle on all CPUs,
# dumps aligned as ingest applies them (-align ingest).
#
#   scripts/release-oracle.sh        # or, detached with the fuzzing: scripts/long-run.sh
#
# Needs the pinned window's raw files (make fetch-pinned). Writes one raw file
# per size under results/raw/oracle/ and the aggregate results/oracle.txt. Run
# again after a stop, it skips the windows already saved from the same code.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1

# The commit of the code, not of the latest results or docs: resuming compares it.
# The replay report is left out: a change to it must not discard saved windows.
# (The oracle takes only lockWindow from it, and resume compares the window.)
rev="$(git log -1 --format=%H -- '*.go' go.mod go.sum ':(exclude)cmd/rrtool/replay.go' ':(exclude)cmd/rrtool/replay_test.go')"
git diff --quiet HEAD -- '*.go' go.mod go.sum || { echo "release-oracle: uncommitted Go changes; commit first" >&2; exit 1; }

bin="$(mktemp -d)"
trap 'rm -rf "$bin"' EXIT
echo "release-oracle: local · started $(date -u +%Y-%m-%dT%H:%M:%SZ) · code commit $rev"
go build -ldflags "-X github.com/nirmalraj142007-byte/routerewind/internal/version.revision=$rev" -o "$bin/rrtool" ./cmd/rrtool || exit 1

# For a 7.6 GB machine: fewer dumps decoded ahead and a tighter GC than the
# defaults, which let the 28-day reduction grow past 5 GB.
decoders="${DECODERS:-3}"
export GOGC="${GOGC:-50}" GOMEMLIMIT="${GOMEMLIMIT:-4800MiB}"
echo "release-oracle: decoders=$decoders GOGC=$GOGC GOMEMLIMIT=$GOMEMLIMIT"

status=0
# /usr/bin/time reports each run's peak memory.
for run in "-size 28d -n 100000" "-size 1d -days 4 -n 2500000"; do
	# shellcheck disable=SC2086 # the words of $run are separate arguments
	/usr/bin/time -f "release-oracle: $run: peak_rss_kb=%M wall_s=%e" \
		"$bin/rrtool" oracle $run -decoders "$decoders" -resume || status=1
done
echo "release-oracle: finished $(date -u +%Y-%m-%dT%H:%M:%SZ) · exit=$status"
cat results/oracle.txt
exit "$status"
