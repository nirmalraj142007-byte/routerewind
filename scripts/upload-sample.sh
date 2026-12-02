#!/usr/bin/env bash
# Uploads the local sample segment to gs://$BUCKET/segments/prod/sample.rrwd.
# Uses --no-clobber unless --force is passed.
set -euo pipefail

cd "$(dirname "$0")/.."

force=0
while [[ $# -gt 0 ]]; do
  case "$1" in
    --force)
      force=1
      shift
      ;;
    *)
      echo "Usage: $0 [--force]" >&2
      exit 2
      ;;
  esac
done

if [[ ! -f .env.gcp ]]; then
  echo "ERROR: .env.gcp not found in $(pwd)" >&2
  exit 1
fi

set -a
# shellcheck disable=SC1091
source .env.gcp
set +a

: "${BUCKET:?BUCKET must be set in .env.gcp}"

src="data/store/segments/local/sample.rrwd"
dst="gs://${BUCKET}/segments/prod/sample.rrwd"

if [[ ! -f "$src" ]]; then
  echo "ERROR: $src not found; run 'make sample' first" >&2
  exit 1
fi

if [[ "$force" -eq 1 ]]; then
  gcloud storage cp "$src" "$dst"
else
  gcloud storage cp --no-clobber "$src" "$dst"
fi
