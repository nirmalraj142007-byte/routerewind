#!/usr/bin/env bash
# Fails unless each registered ranking file (working tree and HEAD) is byte
# for byte the file of its registration commit, found by the start of its
# commit message:
#   - internal/detect/ranking.go: "Pre-register conflict ranking" (DDR-13,
#     R5). It must not change after the blind run has seen 2018 data.
#   - internal/detect/ranking_v2.go and the signals it ranks by (spread.go,
#     history.go, relations.go): "Register ranking v2.3" (DDR-14). They must
#     not change after registration, before or after the held-out run.
# Needs full history (CI checks out with fetch-depth: 0).
set -euo pipefail
cd "$(dirname "$0")/.."

status=0
check() { # subject file...
	local subject="$1"
	shift
	local commits reg when file
	mapfile -t commits < <(git log --format='%H %s' | awk -v s="$subject" 'index(substr($0, 42), s) == 1 { print $1 }')
	if [ "${#commits[@]}" -ne 1 ]; then
		echo "check-ranking: want exactly one commit whose message starts \"$subject\", found ${#commits[@]}" >&2
		status=1
		return
	fi
	reg="${commits[0]}"
	when="$(git log -1 --format=%cI "$reg")"
	for file in "$@"; do
		if ! git cat-file -e "$reg:$file" 2>/dev/null; then
			echo "check-ranking: $file is not in the registration commit ${reg:0:7}" >&2
			status=1
			continue
		fi
		local ok=1
		if ! git diff --quiet "$reg" HEAD -- "$file"; then
			echo "check-ranking: $file at HEAD differs from registration commit ${reg:0:7} ($when):" >&2
			git --no-pager diff --stat "$reg" HEAD -- "$file" >&2
			ok=0
		fi
		if ! git diff --quiet "$reg" -- "$file"; then
			echo "check-ranking: $file in the working tree differs from registration commit ${reg:0:7} ($when):" >&2
			git --no-pager diff --stat "$reg" -- "$file" >&2
			ok=0
		fi
		if [ "$ok" -eq 1 ]; then
			echo "check-ranking: OK: $file matches registration commit ${reg:0:7} ($when), sha256 $(git show "$reg:$file" | sha256sum | cut -c1-12)"
		else
			status=1
		fi
	done
}

check 'Pre-register conflict ranking' internal/detect/ranking.go
check 'Register ranking v2.3' internal/detect/ranking_v2.go internal/detect/spread.go internal/detect/history.go internal/detect/relations.go
exit "$status"
