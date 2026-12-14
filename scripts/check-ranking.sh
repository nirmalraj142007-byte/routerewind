#!/usr/bin/env bash
# Fails unless internal/detect/ranking.go (working tree and HEAD) is byte for
# byte the file of the pre-registration commit: the one whose message starts
# "Pre-register conflict ranking" (DDR-13, R5). The ranking must not change
# after the blind run has seen 2018 data. Needs full history (CI checks out
# with fetch-depth: 0).
set -euo pipefail
cd "$(dirname "$0")/.."

file=internal/detect/ranking.go
subject='Pre-register conflict ranking'

mapfile -t commits < <(git log --format='%H %s' | awk -v s="$subject" 'index(substr($0, 42), s) == 1 { print $1 }')
if [ "${#commits[@]}" -ne 1 ]; then
	echo "check-ranking: want exactly one commit whose message starts \"$subject\", found ${#commits[@]}" >&2
	exit 1
fi
reg="${commits[0]}"
when="$(git log -1 --format=%cI "$reg")"

if ! git cat-file -e "$reg:$file" 2>/dev/null; then
	echo "check-ranking: $file is not in the pre-registration commit ${reg:0:7}" >&2
	exit 1
fi
status=0
if ! git diff --quiet "$reg" HEAD -- "$file"; then
	echo "check-ranking: $file at HEAD differs from pre-registration commit ${reg:0:7} ($when):" >&2
	git --no-pager diff --stat "$reg" HEAD -- "$file" >&2
	status=1
fi
if ! git diff --quiet "$reg" -- "$file"; then
	echo "check-ranking: $file in the working tree differs from pre-registration commit ${reg:0:7} ($when):" >&2
	git --no-pager diff --stat "$reg" -- "$file" >&2
	status=1
fi
if [ "$status" -eq 0 ]; then
	echo "check-ranking: OK: $file matches pre-registration commit ${reg:0:7} ($when), sha256 $(git show "$reg:$file" | sha256sum | cut -c1-12)"
fi
exit "$status"
