# Load test (R32, R33, R35, R39, R54, R73)

`cloud · server us-central1 · client Cloud Run job us-central1`. Server: Cloud Run service `rewind` (1 vCPU, 1 GiB, max 2 instances, concurrency 80,
`GOMEMLIMIT` 850 MiB). Client: Cloud Run job `k6-load` (2 vCPU, 1Gi, k6 2.4.0, `loadtest/mixed.js`), region measured
`us-central1`. Run `2026-12-26.2`, execution `k6-load-z99nv`, 2026-12-26T00:59:10.213Z to 2026-12-26T01:07:10.368Z. Raw files: `results/raw/k6/2026-12-26.2-*-cloud.json`.
Targets and validity rules were committed before the run: `results/raw/k6/*-targets-cloud.md`. This file is written by
`go run ./cmd/rrtool loadreport`, then **edited by hand** to put client and server latency side by side; running the
command again drops those edits (the Notes section survives).

**Reloads were forced every 60 s in this test. In production a server reloads only when the ingest publishes, every
6 hours.**

Three places time a request: the **client** (k6 in the job), the **server timer** (`/metrics`, inside our handler) and
the **Cloud Run log** (the platform's request log, `2026-12-26-gap-analysis-cloud.txt`). The server timer leaves out
waiting before the handler and delivery after it, so it reads far lower. See Notes.

Load: 60 s at 10 req/s, then point lookups ramping 10 to 200 req/s over 5 min and holding 2 min, beside 5 bulk requests
of 10,000 pairs a second, with a forced swap every 60 s.

**The run is valid**: the job succeeded, the client was not saturated, swaps succeeded and no generation was published.

## Predictions vs results (P13)

All `cloud`, server and client in us-central1. Verdicts use the server timer, as written before the run.

| P13 prediction | Client (k6) | Server timer | Cloud Run log | Verdict |
| --- | --- | --- | --- | --- |
| Cold start p99 ≤ 6 s, 10 cold starts (`results/coldstart.md`) | 4.54 s to first byte | 2.47 s at most, process start to index loaded | not collected | **HIT** |
| Warm p99 ≤ 25 ms, point lookups | 111.89 ms (ramp and hold, reloads included) | 0.37 ms steady | 40.75 ms steady | **HIT** (the log would say MISS) |
| Swap-window p99 ≤ 1.5 × steady | not recorded by window | 0.42 / 0.37 ms = 1.12 × | 200.00 / 40.75 ms = 4.91 × | **HIT** (the log would say MISS) |
| 429s = 0 in the ramp | 0 (whole run) | | | **HIT** |
| Peak swap memory ≤ 850 MiB | | 461 MiB | | **HIT** |

## Targets written before the run

| # | Target | Client (k6) | Server timer | Cloud Run log | Verdict |
| --- | --- | --- | --- | --- | --- |
| T1 | Server p50 ≤ 5 ms and p99 ≤ 25 ms (R32) | p50 12.52, p99 111.89 ms | p50 0.07, p99 0.37 ms | p50 1.56, p99 40.75 ms | **HIT** (the log would say MISS) |
| T2 | Swap-window p99 ≤ 1.5 × steady (R32) | not recorded by window | 1.12 × | 4.91 × | **HIT** (the log would say MISS) |
| T3 | Bulk server p99 ≤ 250 ms (R33) | 1,286.14 ms | 301.87 ms | 1,267.76 ms | **MISS** |
| T4 | 429 count = 0 | 0 | | | **HIT** |
| T5 | Error rate ≤ 0.1% (R39) | 0.000% | | | **HIT** |
| T6 | Peak memory ≤ 850 MiB (R35) | | 461 MiB | | **HIT** |

## Latency by traffic, client and server

`cloud`: server and client in us-central1. The client excludes DNS, connect and TLS set-up. Server rows are from the
instance that served the run; its rows for point lookups include the warm-up.

| Traffic | Timed by | Requests | p50 (ms) | p95 (ms) | p99 (ms) | max (ms) |
| --- | --- | --- | --- | --- | --- | --- |
| Point lookups, ramp and hold | Client | 55499 | 12.52 | 39.62 | 111.89 | 2280.29 |
| Point lookups, all | Server timer | 56047 | 0.07 | 0.15 | 0.38 | |
| Point lookups, all | Cloud Run log | 56047 | 1.60 | 26.93 | 99.39 | |
| Bulk 10,000 pairs | Client | 2100 | 113.22 | 677.94 | 1286.14 | 3518.30 |
| Bulk 10,000 pairs | Server timer | 2099 | 42.57 | 135.80 | 301.87 | |
| Bulk 10,000 pairs | Cloud Run log | 2099 | 65.73 | 651.68 | 1267.76 | |
| Point lookups, 60 s warm-up | Client | 601 | 12.64 | 15.96 | 20.02 | 29.63 |

## Server latency, steady and swap windows

`cloud`: timed inside the service (us-central1), load from the k6 job; read from `/metrics`. A request is in the swap
window when any part of it is within 5 s of a swap. Log-bucket histograms: a percentile is off by at most one bucket
(about 19%). Requests that ended in the last 5 s before the scrape are in "all" only.

Source: the k6 job's own scrape at the end of the run (us-central1), the one of the two after-load snapshots that counted the most queries.

| Route | Window | Requests | Server p50 (ms) | Server p95 (ms) | Server p99 (ms) | Cloud Run log p50 (ms) | Cloud Run log p95 (ms) | Cloud Run log p99 (ms) | Client p99 (ms) |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `/v1/lookup` | steady | 45776 | 0.07 | 0.15 | 0.37 | 1.56 | 13.73 | 40.75 | n/a |
| `/v1/lookup` | swap | 9298 | 0.07 | 0.15 | 0.42 | 2.34 | 95.51 | 200.00 | n/a |
| `/v1/lookup` | all | 56047 | 0.07 | 0.15 | 0.38 | 1.60 | 26.93 | 99.39 | 111.89 |
| `/v1/enrich` | steady | 1725 | 41.61 | 82.76 | 151.29 | 63.57 | 644.96 | 1447.33 | n/a |
| `/v1/enrich` | swap | 350 | 50.43 | 319.12 | 573.89 | 142.07 | 850.46 | 1142.86 | n/a |
| `/v1/enrich` | all | 2099 | 42.57 | 135.80 | 301.87 | 65.73 | 651.68 | 1267.76 | 1286.14 |

Swap p99 / steady p99, point lookups: **1.12 ×** by the server timer, 4.91 × by the Cloud Run log. Bulk: 3.79 × by the
timer, 0.79 × by the log, whose bulk tail comes after our timer stops, with or without a reload. The client has no
per-request record, so no client figure by window.

Coverage: this instance counts 56047 lookups and 2099 bulk requests; k6 sent 56100 and 2100. Before the run the service
had counted 0 of these two routes. Up to 2 instances ran and `/metrics` answers from one, so these server figures
are **partial**: they hold 99.91% of the requests.

The other snapshot, the operator's scrape after the run (curl from a laptop), counted 53 lookups (server p99 0.66 ms, Cloud Run log
8.64 ms) and 1 bulk request (server 185.07 ms, log 178.91 ms); the client cannot be split by instance. The two snapshots add up to exactly the requests sent, so they are the two instances.

## Responses

`cloud`: counted by k6 (us-central1) for every query to the service (us-central1).

| 2xx | 429 | other 4xx | 5xx | no response | error rate |
| --- | --- | --- | --- | --- | --- |
| 58200 | 0 | 0 | 0 | 0 | 0.000% |

Predicted 429s: 0. Measured: 0. 5xx measured: 0. The server has no rate limiter of its own; a 429 would come from
Cloud Run's caps (2 instances of 80), which were not changed.
Cloud Run's own request count over the window, all callers (`request_count`): 200: 58,307.

## Swaps and generation skew (R73)

`cloud`, seen by k6 from `X-Generation` on every query response.

- Forced swaps (every 60 s here, every 6 hours in production): 7 succeeded, 0 refused because one was running (409),
  0 failed. A swap took 2,980 ms at the median and 4,593 ms at most as the client saw it; the load itself, in the server's
  log, took 2,916 ms and 4,529 ms.
- Generations that answered: 76. Seconds in which two answered in the same 5-second bucket: **0**.
- Zero skew is expected by design here: a forced swap reloads the generation already held. It shows nothing about how
  two replicas behave while a new generation is being published, which this run did not test.

## Memory and instances (R35)

`cloud`: the service in us-central1 under the load above.

| Measure | Value |
| --- | --- |
| Max instances (Monitoring `instance_count`, idle and active, sampled each minute; 1 revision(s)) | 2 |
| Peak Go heap, objects only, scraped from `/metrics` every 5 s | 421 MiB |
| Peak memory utilisation (Monitoring, upper bound of its 1% bucket) × 1 GiB | 45% = 461 MiB |
| Limit (R35) | 850 MiB |

Peak used for T6: 461 MiB, **389 MiB under the limit**. The heap figure is partial: it comes from whichever instance answered each scrape.
Both are samples: a peak shorter than the sampling interval can be missed.

## Was the client the bottleneck?

`cloud`: the k6 job in us-central1. CPU and memory are Monitoring's per-minute samples (upper bound of the bucket).

- CPU utilisation, max: **49%** (a run is invalid at 90%).
- Memory utilisation, max: 7%.
- `dropped_iterations`: **0** (0.00% of the planned iterations; the limit for delivered load is 1%).
- The client was not the limit and delivered the planned load.

## Run cost

List price, from this run's usage in us-central1:

| Item | Usage | Price | Cost |
| --- | --- | --- | --- |
| Job `k6-load` vCPU | 1016 vCPU-s | $0.000018 | $0.0183 |
| Service vCPU (Monitoring `billable_instance_time` × 1 vCPU) | 477 vCPU-s | $0.000024 | $0.0114 |
| Requests (k6 `http_reqs`; 58,200 of them queries) | 58,305 | $0.40 per million | $0.0233 |
| **Total** |  |  | **$0.053** |

This falls inside the monthly free tier (180,000 vCPU-s and 2 million requests for services, 240,000 vCPU-s for jobs),
so the expected charge is $0. Memory GiB-seconds, also inside the free tier, are not in this sum.

## Runs

Every run that was made, all `cloud`, server and client in us-central1. Latencies are server p99 from `/metrics`.
An invalid run's figures are shown for the record and score nothing.

| Run | k6 vCPU | k6 CPU max | Valid | Point steady (ms) | Point swap (ms) | Bulk (ms) | 429 | 5xx | Peak MiB | Instances |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `2026-12-26` | 1 | 91% | **no** | 0.44 | 0.42 | 295.01 | 0 | 0 | 451 | 2 |
| `2026-12-26.2` | 2 | 49% | yes (reported) | 0.37 | 0.42 | 301.87 | 0 | 0 | 461 | 2 |

The first valid run is the one reported.

The same runs from the client and the Cloud Run log, p99 in ms (the table above is the server timer):

| Run | Point, client | Point steady, log | Point swap, log | Bulk, client | Bulk, log |
| --- | --- | --- | --- | --- | --- |
| `2026-12-26` (invalid) | 85.97 | 39.21 | 137.41 | 1,315.28 | 1,320.12 |
| `2026-12-26.2` | 111.89 | 40.75 | 200.00 | 1,286.14 | 1,267.76 |

- `2026-12-26` is invalid: the client was saturated (k6 job CPU reached 91%).

## Notes

### Results to read with care

- **Reloads were forced every 60 s here. In production a server reloads only when the ingest publishes, every 6 hours.**
  A load took about 3 s, so here one was running about 5% of the time; in production it would be about 0.014%.
- **The server timer misses most of the delay.** T1 and T2 are scored on it, as written before the run. On Cloud Run's
  request log, single lookups had a steady p99 of 41 ms (over T1's 25 ms) and a swap-window p99 of 200 ms (4.9 × steady,
  over T2's 1.5 ×). Both would be misses on that measure. The verdicts above are left as pre-registered.
- **R33 is MISSED** on either measure.
- **T2 is judged on point lookups**, as written before the run. Bulk did not meet the ratio on the timer (3.79 ×).
- **Two instances** (`2026-12-26.2-instances-cloud.jsonl`). The first loaded at 00:58:26, woken by the scrape before the
  run, and served all 7 forced swaps. A second loaded at 01:05:53, in the last 80 s of the load, and answered the
  operator's scrape afterwards. Both served generation 76.

### Investigation: the client-server gap

Read-only, from data already collected. Numbers and method: `2026-12-26-gap-analysis-cloud.txt`. "Cloud Run log" is the
`latency` of the platform's request log. Google's pages found do not say exactly where its clock starts and stops; here
it stays close to the client.

**Confirmed**

- **Where the server timer runs** (`internal/api/server.go`): from the moment the handler starts to the moment it returns.
  It includes reading the request body, the lookup, encoding, copying the response into buffers, and any wait for the CPU
  in between. It does not include a wait before the handler starts, or delivery of the response after it returns.
- **Little of the gap is between k6 and Cloud Run.** Point lookups: client p50 12.5 ms and p99 112 ms, Cloud Run log
  1.6 ms and 99 ms. Bulk p99: 1,286 ms and 1,266 ms. So most of the delay is in what Cloud Run times
  and our timer does not.
- **k6's own timings** (all requests together, not split by scenario): blocked, connecting and TLS p99 0 ms (connections
  were reused), sending p99 0.41 ms, waiting p99 126 ms, receiving p99 147 ms.
- **Bulk's long tail comes after our timer stops.** Medians: 4.5 ms before it, 42 ms inside, 8 ms after. But 8% of bulk
  requests spent over 300 ms after it, and in the slowest 1% that part is 96% of the time. A response is 3.8 MB.
- **Reloads do slow single lookups,** in both runs. Cloud Run log p99 while a load was running against otherwise: 250 ms
  against 42 ms (run 2), 193 ms against 42 ms (run 1). In run 2 about 60% of lookups during a load took over
  25 ms, against about 2% otherwise.
- **A bulk request in progress also slows lookups.** Share over 25 ms: 1.4% with no bulk and no reload, 4.5% with a bulk,
  33% during a reload, 69% with both.

**Likely, not proven**

- The cause is competition for the single vCPU. Per-minute CPU averaged at most 60%, so it would be in bursts.
- The bulk tail is the transfer of 3.8 MB after the handler has handed it off. Why most take under 50 ms and 8% over
  300 ms is not explained.

**Not known**

- Whether a single lookup waits mostly before our timer or after it. Matching log lines to requests was ambiguous for
  more than half of the lookups.
- CPU throttling: the collected data cannot show it.

### Which step of a reload competes for the CPU

| Step | Idle cold start, median | Reload under load, median | Lookup p50 while it ran (Cloud Run log) |
| --- | --- | --- | --- |
| Download and CRC | 1.57 s | 2.41 s | 39 ms |
| bart rebuild | 164 ms | 285 ms | 37 ms |
| Validation | 116 ms | 179 ms | 34 ms |
| No reload | | | 1.6 ms |

- **Confirmed:** lookups were slow during all three steps. The download is the longest, so 2,376 of the 2,819 lookups that
  arrived during a load met it.
- **Likely:** the download costs real CPU (TLS decryption, CRC, copying), since a pure network wait would not slow
  lookups. bart and validation are plain computation.
- **Not known:** each step's share of CPU, and how much is garbage collection. Over the run the collector ran 478 times
  and used 2.1% of available CPU; nothing was recorded per reload. The idle column had startup CPU boost, so the two
  columns are not a like-for-like comparison.

### Possible fixes, none built

Effects are estimates; none was measured.

| Fix | Expected effect | Risk | Re-run |
| --- | --- | --- | --- |
| 1. Give the service 2 vCPU | A reload and requests run side by side. Bulk swap p99 should fall towards the steady 151 ms, so R33 would likely pass. Does not touch the transfer tail | Departs from the design (1 vCPU, R66). Doubles vCPU-seconds: at the blueprint's 30 active hours, about $0.86 a month over the free tier | Load test, cold-start series, cost estimate |
| 2. Pace the reload: load in chunks with pauses, so it uses about half the vCPU | Smaller stalls during a reload, which takes about twice as long. Little gain if the stall is garbage collection | Two generations held longer. Must not slow a cold start | `-race` tests including the swap stress (R26), load test, memory (R35), cold-start series |
| 3. Compress bulk responses when the client asks (standard library gzip) | A much smaller transfer, so a shorter tail at the client | Costs CPU on the same vCPU: server p99 and lookups could get worse. The k6 script must ask for it | API tests, fuzz of the handlers, load test |

Whichever is tried, score the next run on Cloud Run's log as well as on the server timer.

### Other limits

- **Not done from blueprint §10:** k6 uploads its JSON summary only, no per-request CSV, so client latency cannot be split
  into steady and swap windows.
- **Transfer cost assumed:** a run moves about 8 GB from the service to the job. The cost above takes same-region transfer
  as free; this was not checked against billing.
- The request logs behind the analysis expire from Cloud Logging after 30 days and are not committed.
