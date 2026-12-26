# Load test (R32, R33, R35, R39, R54, R73)

`cloud · server us-central1 · client Cloud Run job us-central1`. Server: Cloud Run service `rewind` (1 vCPU, 1 GiB, max 2 instances, concurrency 80,
`GOMEMLIMIT` 850 MiB). Client: Cloud Run job `k6-load` (2 vCPU, 1Gi, k6 2.4.0, `loadtest/mixed.js`), region measured
`us-central1`. Run `2026-12-26.2`, execution `k6-load-z99nv`, 2026-12-26T00:59:10.213Z to 2026-12-26T01:07:10.368Z. Raw files: `results/raw/k6/2026-12-26.2-*-cloud.json`.
Targets and validity rules were committed before the run: `results/raw/k6/*-targets-cloud.md`. This file is written by
`go run ./cmd/rrtool loadreport`.

Load: 60 s at 10 req/s, then point lookups ramping 10 to 200 req/s over 5 min and holding 2 min, beside 5 bulk requests
of 10,000 pairs a second, with a forced swap every 60 s.

**The run is valid**: the job succeeded, the client was not saturated, swaps succeeded and no generation was published.

## Predictions vs results (P13)

All `cloud`, server and client in us-central1.

| P13 prediction | Measured | Verdict |
| --- | --- | --- |
| Cold start p99 ≤ 6 s | 4.54 s over 10 cold starts (`results/coldstart.md`) | **HIT** |
| Warm p99 ≤ 25 ms | 0.37 ms, point lookups, server, steady window | **HIT** |
| Swap-window p99 ≤ 1.5 × steady | 0.42 ms / 0.37 ms = 1.12 × | **HIT** |
| 429s = 0 in the ramp | 0 (whole run) | **HIT** |
| Peak swap memory ≤ 850 MiB | 461 MiB | **HIT** |

## Targets written before the run

| # | Target | Measured | Verdict |
| --- | --- | --- | --- |
| T1 | Server p50 ≤ 5 ms and p99 ≤ 25 ms (R32) | p50 0.07 ms, p99 0.37 ms | **HIT** |
| T2 | Swap-window p99 ≤ 1.5 × steady (R32) | 1.12 × | **HIT** |
| T3 | Bulk server p99 ≤ 250 ms (R33) | 301.87 ms | **MISS** |
| T4 | 429 count = 0 | 0 | **HIT** |
| T5 | Error rate ≤ 0.1% (R39) | 0.000% | **HIT** |
| T6 | Peak memory ≤ 850 MiB (R35) | 461 MiB | **HIT** |

## Client latency

`cloud`: timed by k6 in the job (us-central1) against the service (us-central1). Excludes DNS, connect and TLS set-up.

| Traffic | Requests | p50 (ms) | p95 (ms) | p99 (ms) | max (ms) |
| --- | --- | --- | --- | --- | --- |
| Point lookups, ramp and hold | 55499 | 12.52 | 39.62 | 111.89 | 2280.29 |
| Bulk 10,000 pairs | 2100 | 113.22 | 677.94 | 1286.14 | 3518.30 |
| Point lookups, 60 s warm-up | 601 | 12.64 | 15.96 | 20.02 | 29.63 |

## Server latency, steady and swap windows

`cloud`: timed inside the service (us-central1), load from the k6 job; read from `/metrics`. A request is in the swap
window when any part of it is within 5 s of a swap. Log-bucket histograms: a percentile is off by at most one bucket
(about 19%). Requests that ended in the last 5 s before the scrape are in "all" only.

Source: the k6 job's own scrape at the end of the run (us-central1), the one of the two after-load snapshots that counted the most queries.

| Route | Window | Requests | p50 (ms) | p95 (ms) | p99 (ms) |
| --- | --- | --- | --- | --- | --- |
| `/v1/lookup` | steady | 45776 | 0.07 | 0.15 | 0.37 |
| `/v1/lookup` | swap | 9298 | 0.07 | 0.15 | 0.42 |
| `/v1/lookup` | all | 56047 | 0.07 | 0.15 | 0.38 |
| `/v1/enrich` | steady | 1725 | 41.61 | 82.76 | 151.29 |
| `/v1/enrich` | swap | 350 | 50.43 | 319.12 | 573.89 |
| `/v1/enrich` | all | 2099 | 42.57 | 135.80 | 301.87 |

Swap p99 / steady p99: **1.12 ×** for point lookups, 3.79 × for bulk.

Coverage: this instance counts 56047 lookups and 2099 bulk requests; k6 sent 56100 and 2100. Before the run the service
had counted 0 of these two routes. Up to 2 instances ran and `/metrics` answers from one, so these server figures
are **partial**: they hold 99.91% of the requests.

The other snapshot, the operator's scrape after the run (curl from a laptop), counted 53 lookups (p99 0.66 ms) and 1 bulk
requests (p99 185.07 ms). The two snapshots add up to exactly the requests sent, so they are the two instances.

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

- Forced swaps: 7 succeeded, 0 refused because one was running (409), 0 failed. A swap took 2980.43 ms at the median,
  4592.74 ms at most, as the client saw it.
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

- `2026-12-26` is invalid: the client was saturated (k6 job CPU reached 91%).

## Notes

- **T3 is missed.** Bulk server p99 was 302 ms against 250 ms. In the steady window it was 151 ms; in the swap window
  574 ms. The likely cause, not verified: a reload runs on the same single vCPU that a 10,000-pair request needs. Forced
  swaps every 60 s are far more frequent than the 6-hourly ones, but the target was written for this load and it stands.
  Run 1, invalid, gave 295 ms. Nothing was changed or re-run for this.
- **T2 is judged on point lookups**, as written before the run. Bulk requests did not meet the same ratio (3.79 ×).
- **Two instances** (`2026-12-26.2-instances-cloud.jsonl`, the server's log lines). The first loaded at 00:58:26, woken by
  the scrape before the run, and served all 7 forced swaps. A second loaded at 01:05:53, in the last 80 s of the load,
  and answered the operator's scrape afterwards. Both served generation 76.
- **The client sees much more than the server:** point p99 112 ms against 0.37 ms, bulk p99 1,286 ms against 302 ms. The
  client's time includes the network, Cloud Run's front end and the transfer of the response. The gap was not broken
  down.
- **Not done from blueprint §10:** k6 uploads its JSON summary only, no per-request CSV.
