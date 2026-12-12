#!/usr/bin/env bash
# Smoke test against a running RouteRewind server URL.
# Usage: SMOKE_T=<RFC3339> scripts/smoke.sh <url>
set -euo pipefail

if [[ $# -ne 1 || -z "$1" ]]; then
  echo "Usage: SMOKE_T=<RFC3339> $0 <url>" >&2
  exit 2
fi

url="${1%/}"
smoke_t="${SMOKE_T:-2026-11-28T12:00:00Z}"

health_code="$(curl -sS -o /dev/null -w '%{http_code}' "${url}/healthz")"
if [[ "$health_code" == "200" ]]; then
  echo "PASS: /healthz -> 200"
elif [[ "$health_code" == "404" && "$url" == *.run.app* ]]; then
  # Google Frontend reserves /healthz on *.run.app and returns 404 at the edge;
  # verify the container is actually reachable via / (must include x-request-id).
  root_headers="$(curl -sS -D - -o /dev/null "${url}/")"
  root_code="$(awk 'NR==1 {print $2}' <<<"$root_headers")"
  if [[ "$root_code" == "200" ]] && grep -qi '^x-request-id:' <<<"$root_headers"; then
    echo "PASS: / -> 200 (/healthz is reserved by Google Frontend on *.run.app and returned 404)"
  else
    echo "FAIL: ${url}/healthz returned HTTP 404 and ${url}/ returned HTTP ${root_code:-unknown}" >&2
    exit 1
  fi
else
  echo "FAIL: ${url}/healthz returned HTTP ${health_code} (expected 200)" >&2
  exit 1
fi

deadline=$((SECONDS + 60))
ready_code=""
while [[ "$SECONDS" -lt "$deadline" ]]; do
  ready_code="$(curl -sS -o /dev/null -w '%{http_code}' "${url}/readyz" || true)"
  if [[ "$ready_code" == "200" ]]; then
    break
  fi
  sleep 2
done

if [[ "$ready_code" != "200" ]]; then
  echo "FAIL: ${url}/readyz did not return 200 within 60 s (last HTTP ${ready_code})" >&2
  exit 1
fi
echo "PASS: /readyz -> 200"

# The served window moves with every generation: a SMOKE_T outside it (the CI
# variable predates the prod window) is replaced by the window's midpoint.
meta="$(curl -fsS "${url}/v1/meta")"
win_start="$(jq -r '.window_start' <<<"$meta")"
win_end="$(jq -r '.window_end' <<<"$meta")"
to_epoch() { date -u -d "$1" +%s; }
if [[ "$(to_epoch "$smoke_t")" -lt "$(to_epoch "$win_start")" || "$(to_epoch "$smoke_t")" -ge "$(to_epoch "$win_end")" ]]; then
  mid=$(( ($(to_epoch "$win_start") + $(to_epoch "$win_end")) / 2 ))
  echo "NOTE: SMOKE_T=${smoke_t} is outside the served window [${win_start}, ${win_end}); using its midpoint"
  smoke_t="$(date -u -d "@${mid}" +%Y-%m-%dT%H:%M:%SZ)"
fi
echo "PASS: /v1/meta -> generation $(jq -r '.generation' <<<"$meta"), window [${win_start}, ${win_end})"

lookup_resp="$(curl -fsS "${url}/v1/lookup?ip=8.8.8.8&t=${smoke_t}")"
if ! jq -e '.prefix != null and (.prefix | type == "string") and (.prefix | length > 0)' <<<"$lookup_resp" >/dev/null; then
  echo "FAIL: /v1/lookup did not return a prefix: $lookup_resp" >&2
  exit 1
fi
prefix="$(jq -r '.prefix' <<<"$lookup_resp")"
echo "PASS: /v1/lookup -> prefix=${prefix}"
