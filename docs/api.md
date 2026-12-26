# RouteRewind HTTP API

Examples assume `BASE=http://localhost:8080`. The data is IPv4 only, from the
route-views2 collector with 17 listed peers.

## Common to every endpoint

- **Errors** have one body: `{"error":{"code":"...","message":"...","field":"..."}}`
  (`field` only when one input is at fault).
- **Headers:** every response has `X-Request-ID`. `/v1/*` and the admin
  endpoints send `Cache-Control: no-store`. No `Access-Control-*` header is
  ever sent: the API is same-origin only.
- **`stale`:** every data answer (lookup, enrich, meta, metrics) says whether
  the data ends more than 7 h 05 min ago, the pipeline's worst-case freshness
  lag. Error bodies carry no data and have no `stale`.
- **Rate limit:** there is no per-client limiter. The limit is capacity: 2
  instances × 80 concurrent requests, beyond which Cloud Run answers 429.
- **Deadline:** 2 s per query request (`RR_REQUEST_TIMEOUT`).
- **Logs:** one line per request with `request_id`, `route`, `status`,
  `duration_ms` and `generation`. Query strings and headers are not logged.

## Shutdown

On SIGTERM the server stops accepting and gives in-flight requests 7 s to
finish, then up to 2 s to stop the data loader and 0.5 s to flush logs, within
the 10 s Cloud Run allows. A request still running after 7 s is cut off.

## Public

### GET /v1/lookup

| | |
| --- | --- |
| Auth | none |
| Request | query `ip` (IPv4 text), `t` (RFC 3339 or Unix seconds), `dataset` (`current`, the default, or `incident-2018`: the 2018-04-24 08:00-16:00 UTC segment loaded once at startup from `RR_INCIDENT_SEGMENT`, never stale) |
| Response 200 | `ip, t, dataset, prefix\|null, origins[], since, until, gap, stale, peers_seen\|null, peers_total, collector, generation, time_basis, semantics`; `peers_total` is the dataset's own peer count: for `current` its manifest's peer list (17), for `incident-2018` the most peers any event of its index was seen by (32); `RR_PEERS_TOTAL` only for a segment that records neither |
| Errors | 400 `bad_ip` (IPv6 included), `bad_t`; 404 `unknown_dataset`; 422 `outside_window`; 503 `not_ready`, `timeout` |
| Idempotent | yes (read) |
| Limit | capacity |

```bash
curl -s "$BASE/v1/lookup?ip=8.8.8.8&t=2026-11-28T12:00:00Z"
```

### POST /v1/enrich

Many lookups in one request, all answered by the same generation.

| | |
| --- | --- |
| Auth | none |
| Request | `Content-Type: application/json`; `{"dataset":"current" \| "incident-2018","pairs":[{"ip":"...","t":"RFC 3339" \| unix}]}`; no other fields |
| Response 200 | `{generation, stale, results:[...]}` in input order; each result has the fields of `/v1/lookup` except `collector` |
| Errors | 400 `bad_request` (malformed), `bad_ip`, `bad_t`; 404 `unknown_dataset`; 413 `too_large`; 415 `unsupported_media_type`; 422 `too_many_pairs`, `outside_window`; 503 `not_ready`, `timeout` |
| Idempotent | yes (read, although a POST) |
| Limit | 10,000 pairs, 1 MiB body, 2 s |

A bad pair fails the whole request; `field` names the first one, such as
`pairs[37].ip` or `pairs[5].t`. If the client disconnects, the work stops,
nothing is written and the log says status 499.

```bash
curl -s -H 'Content-Type: application/json' "$BASE/v1/enrich" \
  -d '{"dataset":"current","pairs":[{"ip":"8.8.8.8","t":"2026-11-28T12:00:00Z"},{"ip":"1.1.1.1","t":1795867200}]}'
```

### GET /v1/conflicts

Detector conflicts, ranked, from `conflicts/<dataset>/gen-<N>.json` (revision
0) or `gen-<N>.r<R>.json` (revision `R`) in the store. A revision is a new
object; no file is ever replaced. The server serves the highest `N` at or below
the dataset's serving generation, and its highest revision. The choice is made
once per serving generation and kept in memory; concurrent requests share one
read of the store, and "no file" is remembered for 30 s.

| | |
| --- | --- |
| Auth | none |
| Request | query `dataset` (`current`, the default, or `incident-2018`), `limit` (1 to 100, default 20), `cursor` (rank offset: the number of items to skip, default 0) |
| Response 200 | `{dataset, generation, revision, ranking, ranking_commit, from, to, total, listed, items:[{rank, child, child_origins, ancestor, ancestor_origins, start, end, peers_seen, addresses, novel, spread_60s, unrelated, evidence}], next_cursor}`; `generation` is the index generation the file belongs to (from its name); `total` is the number of conflicts ranked (`n_ranked`), `listed` how many of the top of them the file holds; pages run over the listed ones; `novel`, `spread_60s`, `unrelated` and `evidence` are left out when the file has none; `next_cursor` is the string offset of the next page, `null` after the last |
| Errors | 400 `bad_limit`, `bad_cursor` (not an integer, negative, or past `listed`); 404 `unknown_dataset` (also `incident-2018` when its segment is not loaded); 503 `not_ready` (index not loaded, or no file at or below its generation); 500 `internal_error` (store, size cap or parse failure) |
| Idempotent | yes (read) |
| Limit | capacity |

```bash
curl -s "$BASE/v1/conflicts?dataset=incident-2018&limit=5"
```

### GET /v1/meta

| | |
| --- | --- |
| Auth | none |
| Request | none |
| Response 200 | `collector, peers_total, window_start, window_end, generation, changes_indexed, updates_processed\|null, freshness_lag_s, stale, swapping, degraded`; all of the `current` dataset (`peers_total` as in `/v1/lookup`) |
| Errors | 503 `not_ready` |
| Idempotent | yes |
| Limit | capacity |

`freshness_lag_s` is now minus `window_end`. `updates_processed` comes from
the manifest that named the generation. `swapping` is true exactly while the
manifest poller loads a newer generation; `degraded` is true after a newer
generation failed its checks and the previous one kept serving.

```bash
curl -s "$BASE/v1/meta"
```

### GET / and /assets/*

The embedded web console. No auth; 404 for a missing file; idempotent.

```bash
curl -s "$BASE/"
```

## Health

### GET /healthz

Liveness: `ok`. No auth, no errors, idempotent. Google's front end reserves
`/healthz` on `*.run.app` and answers 404 itself, so use `/readyz` there.

```bash
curl -s "$BASE/healthz"
```

### GET /readyz

Startup probe: `{ready, degraded, generation}`; 503 with `ready:false` until a
validated generation has loaded. No auth, idempotent.

```bash
curl -s "$BASE/readyz"
```

## Admin

These exist only when `RR_ADMIN_TOKEN` is set (Cloud Run takes it from Secret
Manager, `rr-admin-token`); otherwise each answers 404. Each needs
`Authorization: Bearer <token>`; anything else is 401 `unauthorized`. The token
is compared in constant time and never logged.

```bash
TOKEN="$(gcloud secrets versions access latest --secret=rr-admin-token)"
```

### GET /metrics

| | |
| --- | --- |
| Auth | Bearer |
| Response 200 | `{routes:{"/v1/lookup":{count,p50_ms,p95_ms,p99_ms,errors_4xx,errors_5xx,windows:{steady:{count,p50_ms,p95_ms,p99_ms},swap:{…}},undecided}}, runtime:{goroutines,heap_bytes,gc_cycles,gc_pause_p99_ms,gc_cpu_fraction}, generation, freshness_lag_s\|null, stale, swaps}` |
| Errors | 401, 404 |
| Idempotent | yes |

The latencies are **handler time only**: from the handler's start to its return. Waiting before the handler and
delivering the response are not in them; Cloud Run's request log has a fuller figure (`results/load.md`).

`windows` splits each route's latencies: `swap` holds the requests any part of
which ran within 5 s before or after a swap's atomic Store, `steady` the rest.
`undecided` are requests that ended less than 5 s ago, which a swap may still
claim, so `count` is the three together.

Counts are per instance, since it started. Percentiles come from log buckets
about 19% wide. `errors_4xx` counts client errors (statuses 400 to 499,
including 499 for a client that disconnected) and `errors_5xx` server errors
(500 and above, including 503 `not_ready` and `timeout`). Alert on
`errors_5xx` only: a 4xx says the request was wrong, not the service.

```bash
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/metrics"
```

### GET /debug/pprof/

The index, `cmdline`, `profile`, `symbol` (also POST), `trace`, `heap`,
`goroutine` and `allocs`, with the standard pprof parameters. Errors 401, 404.
Idempotent. Keep `seconds` under Cloud Run's 30 s request timeout.

```bash
curl -s -H "Authorization: Bearer $TOKEN" -o cpu.pprof "$BASE/debug/pprof/profile?seconds=20"
```

### POST /admin/crash

Ends the process with status 2, for failure test F7.

| | |
| --- | --- |
| Auth | Bearer |
| Request | `{"confirm":"F7"}` |
| Response 202 | `{status:"crashing", stale}`, then exit after 100 ms |
| Errors | 400 `confirm_required`; 401; 404 |
| Idempotent | no, by design |

```bash
curl -s -X POST -H "Authorization: Bearer $TOKEN" -d '{"confirm":"F7"}' "$BASE/admin/crash"
```

### POST /admin/swap

Forces a swap and waits for it: the generation the manifest names is loaded,
checked (CRC, `Validate`) and swapped in before the answer. It does so even when
that generation is the one already served, so a swap can be forced and measured
at any time; the scheduled polls load only newer ones. An older generation than
the one served is never loaded. 409 while a poll is already running; 500 if the
load failed (the served generation stays; `degraded: true` if the one that
failed was newer). It reaches one instance, whichever takes the request.

| | |
| --- | --- |
| Auth | Bearer |
| Request | none |
| Response 200 | `{generation, stale}` |
| Errors | 401; 404; 409 `swap_running`; 500 `swap_failed`; 503 `no_poller` |
| Idempotent | yes (the same answers after it; each call reloads and counts in `swaps`) |

The server always runs the poller (every `RR_POLL_INTERVAL`, default 5 min), so
503 `no_poller` is only seen from a handler built without one (tests).

```bash
curl -s -X POST -H "Authorization: Bearer $TOKEN" "$BASE/admin/swap"
```
