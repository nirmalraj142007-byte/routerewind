# Load test (R32, R33, R35, R39, R54, R73)

`cloud · server us-central1 · client Cloud Run job us-central1`. Server: Cloud Run service `rewind` (1 vCPU, 1 GiB, max 2 instances, concurrency 80,
`GOMEMLIMIT` 850 MiB). Client: Cloud Run job `k6-load` (2 vCPU, 1Gi, k6 2.4.0, `loadtest/mixed.js`), region measured
`us-central1`. Run `2026-12-26.2`, execution `k6-load-z99nv`, 2026-12-26T00:59:10.213Z to 2026-12-26T01:07:10.368Z. Raw files: `results/raw/k6/2026-12-26.2-*-cloud.*`.
Targets and validity rules were committed before the run: `results/raw/k6/*-targets-cloud.md`. This file is written by
`go run ./cmd/rrtool loadreport`.

Load: 60 s at 10 req/s, then point lookups ramping 10 to 200 req/s over 5 min and holding 2 min, beside 5 bulk requests
of 10,000 pairs a second, with a forced swap every 60 s.

**Reloads were forced every 60 s in this test. In production a server reloads only when the ingest publishes, every
6 hours.**

**The run is valid**: the job succeeded, the client was not saturated, swaps succeeded and no generation was published.

## How latency is timed

Every latency below is `cloud` (server and client in us-central1) and is named for where it was timed:

- **Client**: k6 in the job. Excludes DNS, connect and TLS set-up.
- **Cloud Run**: the `latency` of the platform's request log (`2026-12-26.2-requestlog-cloud.csv.gz`), exact percentiles.
- **Handler time only**: the server's own timer, read from `/metrics`, from the handler's start to its return. It
  leaves out any wait before the handler and the delivery of the response after it. Log-bucket histograms: a
  percentile is off by at most one bucket (about 19%).

## Requirements

- **R32** (warm and swap-window latency of point lookups): **met on handler time, missed on Cloud Run request latency**.
- **R33** (bulk p99 ≤ 250 ms): **MISSED**.

## Predictions vs results (P13)

| P13 prediction | Client (k6) | Cloud Run | Handler time only | Verdict |
| --- | --- | --- | --- | --- |
| Cold start p99 ≤ 6 s, 10 cold starts (`results/coldstart.md`) | 4.54 s to first byte | not collected | not timed by the handler | **HIT** |
| Warm p99 ≤ 25 ms, point lookups | 111.89 ms (ramp and hold, reloads included) | 40.74 ms, steady | 0.37 ms, steady | **HIT** on handler time, **MISS** on Cloud Run request latency |
| Swap-window p99 ≤ 1.5 × steady | not recorded by window | 4.91 × | 1.12 × | **HIT** on handler time, **MISS** on Cloud Run request latency |

| P13 prediction | Measured | Verdict |
| --- | --- | --- |
| 429s = 0 in the ramp | 0 (whole run) | **HIT** |
| Peak swap memory ≤ 850 MiB | 461 MiB | **HIT** |

## Targets written before the run

The targets file names the server timer, which is handler time only, for T1 to T3. Cloud Run's column was added after
the run.

| # | Target | Client (k6) | Cloud Run | Handler time only | Verdict |
| --- | --- | --- | --- | --- | --- |
| T1 | p50 ≤ 5 ms and p99 ≤ 25 ms, point lookups, steady (R32) | p50 12.52, p99 111.89 ms (all windows) | p50 1.56, p99 40.74 ms | p50 0.07, p99 0.37 ms | **HIT** on handler time, **MISS** on Cloud Run request latency |
| T2 | Swap-window p99 ≤ 1.5 × steady (R32) | not recorded by window | 4.91 × | 1.12 × | **HIT** on handler time, **MISS** on Cloud Run request latency |
| T3 | Bulk p99 ≤ 250 ms (R33) | 1286.14 ms | 1267.76 ms | 301.87 ms | **MISS** |

| # | Target | Measured | Verdict |
| --- | --- | --- | --- |
| T4 | 429 count = 0 | 0 | **HIT** |
| T5 | Error rate ≤ 0.1% (R39) | 0.000% | **HIT** |
| T6 | Peak memory ≤ 850 MiB (R35) | 461 MiB | **HIT** |

## Latency by traffic

Cloud Run and handler rows are from the instance that served the run; for point lookups they include the warm-up.

| Traffic | Timed by | Requests | p50 (ms) | p95 (ms) | p99 (ms) | max (ms) |
| --- | --- | --- | --- | --- | --- | --- |
| Point lookups, ramp and hold | Client (k6) | 55499 | 12.52 | 39.62 | 111.89 | 2280.29 |
| Point lookups, all | Cloud Run | 56047 | 1.60 | 26.93 | 99.39 | 2267.10 |
| Point lookups, all | Handler time only | 56047 | 0.07 | 0.15 | 0.38 | |
| Bulk 10,000 pairs | Client (k6) | 2100 | 113.22 | 677.94 | 1286.14 | 3518.30 |
| Bulk 10,000 pairs | Cloud Run | 2099 | 65.73 | 651.68 | 1267.76 | 3490.92 |
| Bulk 10,000 pairs | Handler time only | 2099 | 42.57 | 135.80 | 301.87 | |
| Point lookups, 60 s warm-up | Client (k6) | 601 | 12.64 | 15.96 | 20.02 | 29.63 |

## Steady and swap windows

A request is in the swap window when any part of it is within 5 s of a swap. The client keeps no per-request record,
so it has no figure by window. Handler figures: the k6 job's own scrape at the end of the run (us-central1), the one of the two after-load snapshots that counted the most
queries; requests that ended in the last 5 s before it are in "all" only.

| Route | Window | Timed by | Requests | p50 (ms) | p95 (ms) | p99 (ms) |
| --- | --- | --- | --- | --- | --- | --- |
| `/v1/lookup` | steady | Cloud Run | 46745 | 1.56 | 13.73 | 40.74 |
| `/v1/lookup` | steady | Handler time only | 45776 | 0.07 | 0.15 | 0.37 |
| `/v1/lookup` | swap | Cloud Run | 9302 | 2.34 | 95.51 | 200.00 |
| `/v1/lookup` | swap | Handler time only | 9298 | 0.07 | 0.15 | 0.42 |
| `/v1/lookup` | all | Cloud Run | 56047 | 1.60 | 26.93 | 99.39 |
| `/v1/lookup` | all | Handler time only | 56047 | 0.07 | 0.15 | 0.38 |
| `/v1/enrich` | steady | Cloud Run | 1747 | 63.57 | 644.96 | 1447.33 |
| `/v1/enrich` | steady | Handler time only | 1725 | 41.61 | 82.76 | 151.29 |
| `/v1/enrich` | swap | Cloud Run | 352 | 142.07 | 850.46 | 1142.87 |
| `/v1/enrich` | swap | Handler time only | 350 | 50.43 | 319.12 | 573.89 |
| `/v1/enrich` | all | Cloud Run | 2099 | 65.73 | 651.68 | 1267.76 |
| `/v1/enrich` | all | Handler time only | 2099 | 42.57 | 135.80 | 301.87 |

| Swap p99 / steady p99 | Client (k6) | Cloud Run | Handler time only |
| --- | --- | --- | --- |
| Point lookups | not recorded | 4.91 × | 1.12 × |
| Bulk | not recorded | 0.79 × | 3.79 × |

Coverage: this instance counts 56047 lookups and 2099 bulk requests; k6 sent 56100 and 2100. Before the run the service
had counted 0 of these two routes. Up to 2 instances ran and `/metrics` answers from one, so the handler figures
are **partial**: they hold 99.91% of the requests.

The other snapshot, the operator's scrape after the run (curl from a laptop), counted 53 lookups (handler p99 0.66 ms) and 1
bulk (185.07 ms). The two snapshots add up to exactly the requests sent, so they are the two instances.
Cloud Run's log for the instances other than the main one: 53 lookups (p99 8.64 ms) and 1 bulk (178.91 ms).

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
  0 failed.
- One swap, client: 2980.43 ms at the median, 4592.74 ms at most.
- The load itself, from the server's `swap` log lines: 2916.12 ms at the median, 4529.35 ms at most (7 swaps).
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

Every run that was made, all `cloud`, server and client in us-central1.
An invalid run's figures are shown for the record and score nothing.

| Run | k6 vCPU | k6 CPU max | Valid | 429 | 5xx | Peak MiB | Instances |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `2026-12-26` | 1 | 91% | **no** | 0 | 0 | 451 | 2 |
| `2026-12-26.2` | 2 | 49% | yes (reported) | 0 | 0 | 461 | 2 |

p99 in ms:

| Run | Timed by | Point steady | Point swap | Bulk |
| --- | --- | --- | --- | --- |
| `2026-12-26` | Client (k6) | 85.97 (all windows) | | 1315.28 |
| `2026-12-26` | Cloud Run | 39.21 | 137.41 | 1320.12 |
| `2026-12-26` | Handler time only | 0.44 | 0.42 | 295.01 |
| `2026-12-26.2` | Client (k6) | 111.89 (all windows) | | 1286.14 |
| `2026-12-26.2` | Cloud Run | 40.74 | 200.00 | 1267.76 |
| `2026-12-26.2` | Handler time only | 0.37 | 0.42 | 301.87 |

The first valid run is the one reported.

- `2026-12-26` is invalid: the client was saturated (k6 job CPU reached 91%).

## Notes

### Results to read with care

- **Reloads were forced every 60 s here. In production a server reloads only when the ingest publishes, every 6 hours.**
  A load took about 3 s, so here one was running about 5% of the time; in production it would be about 0.014%.
- **R32 is met on handler time, missed on Cloud Run request latency.** T1 and T2 are scored on handler time, as written
  before the run. On Cloud Run's request log, point lookups had a steady p99 of 41 ms (over T1's 25 ms) and a
  swap-window p99 of 200 ms (4.9 × steady, over T2's 1.5 ×).
- **R33 is MISSED.**
- **T2 is judged on point lookups**, as written before the run. Bulk did not meet the ratio on handler time (3.79 ×).
- **Two instances** (`2026-12-26.2-instances-cloud.jsonl`). The first loaded at 00:58:26, woken by the scrape before the
  run, and served all 7 forced swaps. A second loaded at 01:05:53, in the last 80 s of the load, and answered the
  operator's scrape afterwards. Both served generation 76.

### Why Cloud Run's figures are so much higher than handler time

Numbers and method: `2026-12-26-gap-analysis-cloud.txt`. Google's pages found do not say exactly where the request log's
clock starts and stops; here it stays close to the client.

**Confirmed**

- **What handler time leaves out** (`internal/api/server.go`): any wait before the handler starts, writing the request's
  log line, and delivery of the response after the handler returns. It does include reading the request body, the lookup,
  encoding, and any wait for the CPU in between.
- **Little of the gap is between k6 and Cloud Run.** Point lookups: client p50 12.5 ms and p99 112 ms, Cloud Run 1.6 ms
  and 99 ms. Bulk p99: 1,286 ms and 1,268 ms.
- **Bulk's long tail comes after the handler returns.** Medians: 4.5 ms before the handler, 42 ms inside it, 8 ms after.
  But 8% of bulk requests spent over 300 ms after it, and in the slowest 1% that part is 96% of the time. A response is
  3.8 MB.
- **Reloads slow point lookups,** in both runs. Cloud Run p99 while a load was running against otherwise: 250 ms against
  42 ms (run 2), 193 ms against 42 ms (run 1).
- **A bulk request in progress also slows lookups,** but is not the whole story. Lookup p99 with neither a bulk nor a
  reload: 32 ms. With a bulk: 60 ms. During a reload: 159 ms. With both: 264 ms.

**Not known**

- Why lookups still have a 32 ms p99 with no bulk and no reload.
- Why most bulk responses leave within 50 ms of the handler returning and 8% take over 300 ms.

### Where the CPU goes

`results/profile.md`: four 25 s CPU profiles under a fifth of this test's traffic, two with no reload and two with
reloads forced back to back.

- **The CPU is not full on average:** 12% and 17% of the vCPU without reloads, 38% and 50% with them. So the delays
  likely come in bursts that hold the one vCPU.
- **One bulk request takes 84 ms of CPU,** before garbage collection: JSON encoding 36 ms, the lookups 27 ms, JSON
  decoding 14 ms, reading, writing and the rest 7 ms. A point lookup takes 0.11 ms. At this test's 5 bulk requests a
  second, bulk alone would use about 0.4 of the vCPU.
- **One reload takes 1.4 s of CPU,** before garbage collection: download 0.93 s (TLS, HTTP/2 and copying into the
  arrays), bart rebuild 0.23 s, validation 0.22 s, CRC 0.02 s.

### Decision: neither latency fix was built

Decided 2026-12-26. R32 on Cloud Run request latency and R33 stay **MISSED**.

- **Hand-written bulk JSON encoder: not built.** It is not expected to turn either miss into a pass.
- **Second vCPU: not built.** It departs from the design (1 vCPU, R66) and costs more.

**Future work:**

1. The hand-written bulk JSON encoder (below).
2. A second vCPU (below).
3. Find out why single lookups still have a 32 ms p99 on Cloud Run with no bulk and no reload. It is unexplained, and
   neither fix above addresses it.

### The two fixes considered

**Write the bulk response with a hand-written JSON appender** (standard library `strconv`, a reused buffer, the same
bytes as today), in place of `encoding/json`.

- **Why this one:** encoding is the largest step of a bulk request (43% of its CPU) and the largest named step of
  everything the service did without reloads (25%). It costs nothing to run and stays inside the design.
- **Expected effect (an estimate, not measured):** encoding from about 36 ms to about 10 ms, so a bulk request from
  84 ms to about 58 ms of CPU, with less garbage to collect. Bulk handler time and lookup p99 on Cloud Run should fall.
- **What it will not do:** it is not expected to turn either miss into a pass. Lookup p99 was 32 ms with no bulk at all,
  reloads are untouched, and the 3.8 MB transfer stays.
- **Risk:** a difference in the bytes a client sees. **Re-run:** API and golden tests, a test comparing the two encoders
  on random answers, fuzz of the handlers, the load test.

The larger lever is a second vCPU, which lets a bulk request or a reload run beside lookups. It departs from the design
(1 vCPU, R66) and at 30 active hours a month would cost about $0.86 over the free tier.

### Other limits

- **Not done from blueprint §10:** k6 uploads its JSON summary only, no per-request CSV, so client latency cannot be split
  into steady and swap windows.
- **Cold starts** are timed at the client and by process phase (`results/coldstart.md`), not by the handler.
- **Transfer cost assumed:** a run moves about 8 GB from the service to the job. The cost above takes same-region transfer
  as free; this was not checked against billing.
