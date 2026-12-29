#!/usr/bin/env bash
# Fails if anything under results/raw was added, changed or deleted since the
# evidence-freeze tag (blueprint §10). Before the tag exists there is nothing
# to check. Needs the tag and its history (CI checks out with fetch-depth: 0).
set -euo pipefail
cd "$(dirname "$0")/.."

tag=evidence-freeze
if ! git rev-parse -q --verify "refs/tags/$tag" >/dev/null; then
	echo "freeze-check: no $tag tag yet, nothing is frozen"
	exit 0
fi
changed="$(git diff --name-only "$tag" HEAD -- results/raw)"
if [ -n "$changed" ]; then
	echo "raw evidence changed after freeze" >&2
	echo "$changed" >&2
	exit 1
fi
echo "freeze-check: OK: results/raw is as it was at $tag ($(git log -1 --format='%h, %cI' "$tag"))"
