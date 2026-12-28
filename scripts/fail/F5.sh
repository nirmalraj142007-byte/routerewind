#!/usr/bin/env bash
# F5 (blueprint §10, R60): the archive slow and failing. The ingest job runs
# incrementally over a copy of the local store, reading the archive through
# rrtool faultproxy: 10 s latency on every request, half of them answered 503
# (seeded, so the run repeats), and the window's table dump always 503, so that
# one file is certain to use every attempt. Asserts: exit status 1, 3 attempts
# with exponential backoff, and nothing written.
# Local; data/store is only read. The dump never reaches RouteViews; at most
# three update files are fetched from it.
# Env: SEED (default 1), PORT (default 9099).
# Usage: scripts/fail/F5.sh   (make fail-F5; needs a generation in data/store)
set -euo pipefail
# shellcheck source=scripts/fail/lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

start_log F5 local
seed="${SEED:-1}"
port="${PORT:-9099}"
base=data/store
tmp="$(mktemp -d /var/tmp/rr-f5.XXXXXX)"
proxy_pid=""
cleanup() {
  if [[ -n "$proxy_pid" ]]; then
    kill "$proxy_pid" 2>/dev/null || true
    wait "$proxy_pid" 2>/dev/null || true
  fi
  rm -rf "$tmp"
  end_log
}
trap cleanup EXIT

[[ -f $base/prod/manifest.json ]] || die "no generation in $base under prod"
! (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null || die "port $port is in use"
for f in prod/manifest.json "$(jq -r .current.segment $base/prod/manifest.json)" "$(jq -r .current.state $base/prod/manifest.json)"; do
  mkdir -p "$tmp/store/$(dirname "$f")"
  cp "$base/$f" "$tmp/store/$f"
  [[ ! -f $base/$f.gen ]] || cp "$base/$f.gen" "$tmp/store/$f.gen"
done

cursor="$(jq -r .input_cursor.time $base/prod/manifest.json)"
end=$(($(date -u -d "$cursor" +%s) + 900))
((end % 7200 == 0)) || die "the window ends at $(date -u -d "@$end" +%FT%TZ), where no table dump starts"
upto="$(date -u -d "@$((end + 2700))" +%FT%TZ)"
dump="rib.$(date -u -d "@$end" +%Y%m%d.%H%M).bz2"
echo "local generation $(jq -r .current.gen $base/prod/manifest.json), window ends $(date -u -d "@$end" +%FT%TZ), -upto $upto, seed $seed, always failing: $dump"

go build -o "$tmp/rrtool" ./cmd/rrtool
"$tmp/rrtool" faultproxy -listen "127.0.0.1:$port" -upstream https://archive.routeviews.org \
  -latency 10s -fail 0.5 -seed "$seed" -fail-match "$dump" >"$tmp/proxy.out" 2>"$tmp/proxy.log" &
proxy_pid=$!
for _ in $(seq 1 30); do
  grep -q 'listening' "$tmp/proxy.out" && break
  kill -0 "$proxy_pid" 2>/dev/null || die "the proxy exited: $(tail -n 3 "$tmp/proxy.log")"
  sleep 0.2
done
cat "$tmp/proxy.out"

snapshot() { (cd "$tmp/store" && find . -type f -print0 | sort -z | xargs -0 sha256sum); }
snapshot >"$tmp/store.before"

export RR_STORE=dir RR_DIR="$tmp/store" RR_PREFIX=prod
echo "go run ./cmd/ingest incremental -source http -archive-base http://127.0.0.1:$port -upto $upto"
status=0
go run ./cmd/ingest incremental -source http -archive-base "http://127.0.0.1:$port" -peers data/peers.json \
  -upto "$upto" >"$tmp/result.json" 2>"$tmp/ingest.log" || status=$?
echo "--- ingest log"
grep -E '"msg":"(ingest|retrying|body broke off|published)"|"level":"ERROR"|^exit status' "$tmp/ingest.log" || true
echo "--- proxy log"
cat "$tmp/proxy.log"

check "the ingest exited 1 (got $status)" test "$status" -eq 1
# The sleeps before attempts 2 and 3 of the dump, in ns.
retry_sleep() {
  jq -R -r --arg f "$dump" --argjson n "$1" \
    'fromjson? | select(.msg == "retrying" and (.file | endswith($f)) and .attempt == $n) | .sleep' "$tmp/ingest.log"
}
s2="$(retry_sleep 2)"
s3="$(retry_sleep 3)"
echo "sleeps before attempt 2: ${s2:-none} ns, before attempt 3: ${s3:-none} ns"
# Full jitter: each sleep is uniform in [0, ceiling), and the ceiling doubles
# from 500 ms. One sleep need not be longer than the one before it.
check "a log line for attempt 2 of $dump, after a sleep under 500 ms" test -n "$s2" -a "${s2:-500000000}" -lt 500000000
check "a log line for attempt 3 of $dump, after a sleep under 1 s (the ceiling doubled)" \
  test -n "$s3" -a "${s3:-1000000000}" -lt 1000000000
check "the run gave up after 3 attempts" grep -q '"level":"ERROR".*gave up after 3 attempts' "$tmp/ingest.log"
asked="$(grep -c "path=[^ ]*$dump .*answer=503" "$tmp/proxy.log" || true)"
check "the proxy was asked for $dump exactly 3 times, answering 503 ($asked)" test "$asked" = 3
# Consecutive attempts are at least the 10 s latency apart.
mapfile -t times < <(grep "path=[^ ]*$dump " "$tmp/proxy.log" | sed 's/^time=\([^ ]*\) .*/\1/')
if ((${#times[@]} == 3)); then
  g1=$(($(date -d "${times[1]}" +%s%3N) - $(date -d "${times[0]}" +%s%3N)))
  g2=$(($(date -d "${times[2]}" +%s%3N) - $(date -d "${times[1]}" +%s%3N)))
  echo "gaps between the 3 requests: $g1 ms, $g2 ms"
  check "each attempt waited out the 10 s latency" test "$g1" -ge 10000 -a "$g2" -ge 10000
fi
check "nothing was published" absent '"msg":"published"' "$tmp/ingest.log"
snapshot >"$tmp/store.after"
check "the manifest is unchanged" cmp "$tmp/store/prod/manifest.json" "$base/prod/manifest.json"
check "the store holds the same files with the same bytes: no new object" cmp "$tmp/store.before" "$tmp/store.after"
finish
