# Load test pass/fail targets, written before the run

`cloud`: server Cloud Run service `rewind` (1 vCPU, 1 GiB, max 2 instances, concurrency 80) in us-central1; client Cloud
Run job `k6-load` (1 vCPU, 1 GiB, k6 2.4.0, `loadtest/mixed.js`) in us-central1. Written 2026-12-26, before the first
run of `mixed.js` against the service. Sources: blueprint §5 and §10, `results/PREDICTIONS.md` P13.

## Targets

| # | Target | Judged on |
| --- | --- | --- |
| T1 | Warm server p50 ≤ 5 ms and p99 ≤ 25 ms (R32) | `/v1/lookup`, steady window of `/metrics` |
| T2 | Swap-window p99 ≤ 1.5 × steady p99 (R32) | `/v1/lookup`, `/metrics`; the `/v1/enrich` ratio is reported too |
| T3 | Bulk 10,000 pairs server p99 ≤ 250 ms (R33) | `/v1/enrich`, all of `/metrics` (steady and swap) |
| T4 | 429 count = 0 (P13) | k6 counters |
| T5 | Error rate ≤ 0.1% (R39): 429, other 4xx, 5xx and no response, over all query responses | k6 counters |
| T6 | Peak memory ≤ 850 MiB during swaps under load (R35) | the higher of the scraped Go heap peak and Cloud Monitoring's peak memory utilisation × 1024 MiB (upper bound of its bucket). Over, or out of memory, is a MISS; the memory is not raised |

## When a run is invalid

A run is invalid only for a technical reason. It is kept, explained, and then repeated. A missed target is not a reason.

- The client was saturated: CPU utilisation of the `k6-load` job reached 90% in any Monitoring sample.
- The job failed, its summary was lost, or no forced swap succeeded.
- An ingest published a generation during the run.

`dropped_iterations` is reported either way. If more than 1% of the planned iterations were dropped while the client
was not saturated, the stated load was not delivered and T1 to T3 are scored MISS.

## Known limits, stated in advance

- Forced swaps reload the generation already held, so no generation skew is expected. Zero skew would not show how two
  replicas behave when a new generation is published.
- `/metrics` answers from one instance. With two instances its numbers are partial.
- Heap is sampled every 5 s and Monitoring memory is sampled by the platform: a shorter peak can be missed.

## Addendum, written after run 1 and before run 2

Run 1 (`2026-12-26`, 00:32 to 00:40 UTC) is invalid under the rule above: the `k6-load` job's CPU utilisation reached
91% (per-minute means rose from 66% to 90% over the load). It is kept and reported.

For run 2 the `k6-load` job has **2 vCPU** instead of 1, so that the client is not the limit. Memory stays at 1 GiB.
The service, the load (`mixed.js`), the targets T1 to T6 and the validity rules are unchanged. Run 2 starts from zero
service instances, so its `/metrics` histograms hold none of run 1.

What run 1 showed, so that it is on record before run 2: `/v1/lookup` steady p99 0.44 ms and swap p99 0.42 ms;
`/v1/enrich` p99 295 ms (steady 122 ms, swap 426 ms), over the 250 ms of T3; no 429 or 5xx; peak memory 451 MiB.
