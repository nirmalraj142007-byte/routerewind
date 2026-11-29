#!/usr/bin/env bash
# Runs govulncheck and fails when the code calls a vulnerable function,
# except for advisories accepted in docs/VERSIONS.md ("Accepted advisories").
# Any other advisory fails, exactly as `go tool govulncheck ./...` would.
#
#   scripts/govulncheck.sh              # scan ./...
#   scripts/govulncheck.sh scan.json    # check a saved `-format json` scan
set -euo pipefail
cd "$(dirname "$0")/.."

# Keep in sync with docs/VERSIONS.md. Re-check by the date given there.
allowed=(
	GO-2026-4736 # gobgp NEXT_HOP DoS in pkg/server (CVE-2026-30405); no v3 fix; we never run the server
)

if [ $# -gt 0 ]; then
	scan="$(cat "$1")"
else
	scan="$(go tool govulncheck -format json ./...)"
fi

# A finding whose innermost trace frame names a function is one the code
# calls (what text-mode govulncheck reports and fails on).
called="$(jq -r 'select(.finding != null and .finding.trace[0].function != null) | .finding.osv' <<<"$scan" | sort -u)"

status=0
for id in $called; do
	ok=0
	for a in "${allowed[@]}"; do
		[ "$id" = "$a" ] && ok=1
	done
	if [ "$ok" -eq 1 ]; then
		echo "govulncheck: $id is called but accepted (docs/VERSIONS.md)"
	else
		echo "govulncheck: $id is called and NOT accepted: https://pkg.go.dev/vuln/$id"
		status=1
	fi
done
for a in "${allowed[@]}"; do
	if ! grep -qx "$a" <<<"$called"; then
		echo "govulncheck: accepted $a is no longer reported; remove it from the allowlist and docs/VERSIONS.md"
	fi
done
if [ "$status" -ne 0 ]; then
	echo "govulncheck: FAIL"
	exit 1
fi
echo "govulncheck: OK (no unaccepted called vulnerabilities)"
