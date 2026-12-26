# Cold starts (R34, R55, V23)

`cloud`: server Cloud Run service `rewind` in us-central1 (revision `rewind-00059-68d`: 1 vCPU, 1 GiB, min instances 0,
startup CPU boost, `/readyz` startup probe every 2 s); client the Cloud Run job `k6-load` in us-central1. 2026-12-25,
16:01 to 19:26 UTC. Raw records: `results/raw/coldstart/2026-12-25-cloud.jsonl`; the server log lines behind the probe
times: `results/raw/coldstart/2026-12-25-probes-cloud.jsonl`.

## Result

**Cold start p99 = 4.54 s over 10 cold starts (p50 4.37 s). The target (R34: at most 6 s) is met.** With 10 samples the p99 is the
largest one.

| Seconds | min | p50 | p99 | max |
| --- | --- | --- | --- | --- |
| Time to first byte | 4.24 | 4.37 | 4.54 | 4.54 |
| Whole request, DNS, connect and TLS included | 4.26 | 4.39 | 4.56 | 4.56 |

All 10 are valid, none left out.

## Method

`scripts/coldstart.sh`, 10 iterations, each started at least 20 minutes after the previous one finished:

1. Wait until Cloud Monitoring reports 0 instances in two readings 60 s apart.
2. Run `k6-load` with `cold.js`: one `GET /v1/lookup` for the state 24 hours earlier. k6 runs in the region, so the
   time does not include a user's distance to us-central1.
3. Read the `coldload` and request log lines. An iteration counts only if the answer was 200 and came from the instance
   that logged the load, and that process started after the request was sent.

One trial iteration before the series (4.23 s) is in `results/raw/coldstart/trial/` and is not counted.

## The four parts of the load

| | min | p50 | max |
| --- | --- | --- | --- |
| Download from Cloud Storage into the arrays (read, s) | 1.41 | 1.56 | 1.97 |
| CRC verify (ms) | 11 | 12 | 17 |
| bart rebuild (lpm, ms) | 151 | 164 | 199 |
| Forest load and validation (ms) | 104 | 116 | 129 |
| Load, start to finish (s) | 1.70 | 1.88 | 2.34 |

The forest is stored in the segment, so it is read with the download and not rebuilt (`forest_ms` = 0). What remains of
"forest load" is the validation of every index invariant, the forest's included.

## Where the whole time goes

| Seconds | min | p50 | max |
| --- | --- | --- | --- |
| Request sent to server process start (derived) | 0.75 | 1.04 | 1.31 |
| Process start to index loaded | 1.81 | 2.00 | 2.47 |
| Index loaded to first passing startup probe | 0.68 | 1.30 | 1.70 |

The first row is the time to first byte less the other two, so it holds instance scheduling, container start and the
request itself. Medians of parts do not add up exactly to the median of the whole.

**The dominant phase is the download of the segment** (p50 1.56 s, 36% of the p50 time to first byte), then the wait for the startup probe
(1.30 s) and the time before the server process starts (1.04 s). Inside the load itself the download is 83% (medians).

About 30% of a cold start (medians) is a loaded server waiting for the next startup probe. The probe period stays at
2 s, since the target is met.

**Future work:** try a 1 s startup probe period and run the series again. Its effect on cold-start time has not been
measured.

## The 10 iterations

Generation 74: 81,471,368 bytes, 1,223,190 prefixes, 5,567,428 events.
Generation 75, published by the 18:00 UTC ingest during the series: 81,612,576 bytes, 1,223,302 prefixes, 5,582,771 events.

| # | Sent (UTC) | Gen | TTFB (s) | Download (s) | CRC (ms) | bart (ms) | Forest + validate (ms) | Loaded after start (s) | Probe wait (s) | Valid |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | 16:01 | 74 | 4.28 | 1.97 | 17 | 199 | 129 | 2.47 | 0.68 | yes |
| 2 | 16:24 | 74 | 4.54 | 1.53 | 12 | 171 | 120 | 1.98 | 1.30 | yes |
| 3 | 16:46 | 74 | 4.45 | 1.59 | 12 | 166 | 120 | 2.02 | 1.21 | yes |
| 4 | 17:09 | 74 | 4.24 | 1.52 | 11 | 152 | 105 | 1.93 | 1.42 | yes |
| 5 | 17:32 | 74 | 4.53 | 1.62 | 13 | 166 | 128 | 2.08 | 1.70 | yes |
| 6 | 17:54 | 74 | 4.29 | 1.41 | 12 | 151 | 104 | 1.81 | 1.53 | yes |
| 7 | 18:17 | 75 | 4.38 | 1.52 | 15 | 152 | 108 | 1.97 | 1.40 | yes |
| 8 | 18:40 | 75 | 4.51 | 1.60 | 12 | 159 | 112 | 2.03 | 1.17 | yes |
| 9 | 19:03 | 75 | 4.36 | 1.77 | 13 | 177 | 121 | 2.23 | 1.06 | yes |
| 10 | 19:25 | 75 | 4.25 | 1.53 | 12 | 163 | 106 | 1.96 | 1.31 | yes |

## Limits

- Ten samples from one evening in one region. They say little about the tail beyond the largest.
- One request type, a single point lookup, on a service with no other traffic. A second instance starting under load
  is not measured.
- Memory is not measured here; the load test measures it (`results/load.md`, R35).
