# Concurrency evidence (R18, R26, R53, V25)

**Where measured: local.** 13th Gen Intel Core i5-13450HX, 16 logical CPUs,
7.6 GiB RAM, Ubuntu 26.04.1 under WSL2 (Hyper-V guest: timings include the VM),
Go 1.27.4, GOMAXPROCS=16, on mains power (`online=1` in the machine record).
Nothing here was measured in the cloud.

Raw files:

- `results/raw/concurrency/2026-12-10-speedup-local.txt` (decode speed-up, `make bench-ingest`)
- `results/raw/concurrency/2026-12-10-ingest-day-local.txt` (whole-day ingest, wall and peak RSS)
- `results/raw/concurrency/2026-12-23-racestress-local.txt` (swap stress on real data, `rrtool racestress`)

## 1. Decode speed-up of the ingest pipeline (Phase 14)

Input: the 96 update files of route-views2 on 2026-11-07 (157.6 MB bz2,
24,621,847 records of the 17 listed peers), 4 downloaders, 3 repetitions per
setting. Decode = bzip2 + MRT + BGP parse; the record stream is hashed on the
caller's goroutine, where the reducer runs. Median of the 3 reps:

| decoders | wall (s) | speed-up | efficiency | records/s | MB/s (MRT) | max reorder | bound (2 × workers) | peak RSS (MiB) | same stream |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :---: |
| 1 | 43.70 | 1.00× | 100% |   563,413 | 29.0 |  2 |  2 |  802 | yes |
| 2 | 24.56 | 1.78× |  89% | 1,002,364 | 51.6 |  4 |  4 |  813 | yes |
| 4 | 15.86 | 2.75× |  69% | 1,552,192 | 80.0 |  8 |  8 |  775 | yes |
| 8 | 12.79 | 3.42× |  43% | 1,925,482 | 99.2 | 16 | 16 | 1003 | yes |

What it shows:

- **The ceiling is one file.** A file is decoded by one decoder, and the
  day's largest file (09:45, 5,594,063 records, 23% of the day) bounds the
  wall time: speed-up ≤ 24,621,847 / 5,594,063 = **4.4×** however many
  decoders. 8 decoders reach 3.42×, 78% of that ceiling.
- **Backpressure holds.** The reorder buffer never held more than 2 × workers
  decoded files (`max reorder` = `bound` in every run), so one slow file
  blocks intake instead of growing memory (R53).
- **Order is kept.** Every run produced the same record stream
  (SHA-256 `382dcc60…`), whatever the decoder count: the reducer sees the
  files in order, so the output does not depend on scheduling.
- The reducer itself is not the bottleneck: it was busy 0.42–0.44 s of each run.

## 2. Whole-day ingest (Phase 14)

`cmd/ingest full` over one real day (12 table dumps + 96 update files), store
`dir`, wall and peak RSS from `/usr/bin/time`. The segment is byte-identical
(code-version stamp zeroed) for every setting and for the sequential build it
replaced:

| binary | GOMEMLIMIT | decoders | wall (s) | peak RSS (GiB) | under 2 GiB |
| --- | --- | ---: | ---: | ---: | :---: |
| pre-change (sequential) | unset | 1 | 538.57 | 1.56 | yes |
| pipeline | unset | 1 | 451.44 | 1.59 | yes |
| pipeline | unset | 2 | 438.14 | 1.57 | yes |
| pipeline | unset | 4 | 411.50 | 1.56 | yes |
| pipeline | unset | 8 | 411.29 | 1.64 | yes |
| pipeline | 1700MiB | 4 | 463.48¹ | 1.65 | yes |

¹ The GOMEMLIMIT rows ran beside `make test-real` (CPU contention): their wall
times are not comparable. Power was not recorded per run for this table (mains
at 11:00Z).

What it shows: the decode pool saves 24% of the day (538.6 → 411.5 s at 4
decoders); most of the rest is the 12 table dumps, which are streamed into the
reducer on its goroutine (roughly 33 s each, estimated as (411.5 − 15.9 s) / 12, not measured per dump) and are inherently
sequential. Peak memory stays near 1.6 GiB with 4 decoders, which is why the
Cloud Run job runs with 2 GiB, `GOMEMLIMIT=1700MiB` and `-decoders=4`.

Consequence for the job (Phase 15): one day of input costs about 7 minutes
here and about 14.6 minutes on the job's 2 vCPU (section 4), so a job that
has fallen days behind cannot catch up in one 30-minute run.

## 3. Generation swap under load (Phase 15, R26)

`TestPoller_SwapStress` (`internal/serve`, in CI under `-race`): 64 readers
look up the oracle's queries while the poller makes exactly 50 swaps between
two prebuilt generations (the real RouteViews fixture over two different
windows, so they answer differently), one every 10 ms or as fast as loads
allow. It is count-based, not time-based: after each swap the test waits for
another 1,024 lookups, so every generation is read before the next replaces
it. Each reader loads the snapshot once per 16-query "request" and answers all
of it from that snapshot.

| run (local) | swaps | swaps with lookups during the load | lookups | oracle mismatches | wall |
| --- | ---: | ---: | ---: | ---: | ---: |
| `go test -race` | 50 | 50 | 11,912,272 | 0 | 4.5 s |
| `go test -race -cpu 4` | 50 | 50 | 53,368,320 | 0 | 22.5 s |

Zero mismatches: no reader saw a mix of two generations or a half-loaded one.

`testing/synctest` tests for the poller and the swap (fake 5-minute clock):
`TestPoller_SwapOnTick`, `TestPoller_CorruptGenerationKeepsOld`,
`TestPoller_CancelMidLoad`; for shutdown, `internal/serve/shutdown_test.go`; for
pipeline cancellation, `internal/ingest/pipeline_test.go`. Every goroutine of
the code is listed in `docs/goroutines.md`.

### Five minutes on real data (Phase 20, R26, R53)

`go run -race ./cmd/rrtool racestress -dur 5m -readers 64 -swap 10ms -size 1d`
(raw: `results/raw/concurrency/2026-12-23-racestress-local.txt`). Two
consecutive generations of route-views2 on 2026-11-07, about 1.16M prefixes and
1.19M events each: the first built over 00:00–18:00, the second merged from it
over 06:00–24:00, as the ingest job does. They are swapped through the server's
`Holder` every 10 ms while 64 readers check every lookup against the oracle's
answer for the generation they hold.

| run (local) | swaps | lookups | requests with a swap during them | oracle mismatches | data races | goroutines before / after |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 5 min, `-race` | 30,000 | 1,452,989,168 | 439,938 | 0 | 0 | 3 / 3 |

The lookups repeat a **sample of 4,096 queries**, answered by the oracle for both
generations beforehand; the two answers differ for 3,989 of them, so a stale or
mixed answer would show. The sample is small because of time, not memory: the
oracle scans all 1.2M intervals for every query, about 70 ms of CPU under
`-race`. Peak RSS was 2.6 GiB on a 7.6 GiB laptop. The generations are built in
memory, so loading segments is not part of this run; `TestPoller_SwapStress`
covers that.

## 4. Ingest job on Cloud Run: catch-up and memory (Phase 15)

**Where measured: cloud.** Cloud Run job `rr-ingest`, us-central1, 2 vCPU,
2 GiB, `GOMEMLIMIT=1700MiB`, `-decoders=4`, input streamed from
archive.routeviews.org, on 2026-12-12 (UTC). Prod was seeded with gen 1
(2026-12-03 to 12-05) and then caught up to the present over 7 executions.
Window durations are the job's own `published` log (`duration_s`); memory is
Cloud Monitoring `run.googleapis.com/container/memory/usage`
(`resource.type="cloud_run_job"`), the largest sample in each execution.

| execution | started–ended | args | windows | gens | span per window | seconds per window | peak memory |
| --- | --- | --- | ---: | --- | ---: | --- | ---: |
| rr-ingest-gq9zn | 15:06–15:21 | 24 h cap (first image) | 1 | 2 | 24 h | 882 | 1.29 GiB (1,322 MiB) |
| rr-ingest-tpnpt | 15:25–15:41 | 24 h cap (first image) | 1 | 3 | 24 h | 875 | 1.35 GiB (1,382 MiB) |
| rr-ingest-4plx8 | 15:53–16:11 | defaults: 6 h, budget 22m | 3 | 4–6 | 6 h | 339, 375, 374 | **1.56 GiB (1,600 MiB)** |
| rr-ingest-g5hh4 | 16:12–16:33 | `-max-span=30h -budget=22m` | 1 | 7 | 30 h | 1,251 | 1.52 GiB (1,558 MiB) |
| rr-ingest-md4b5 | 16:34–16:54 | `-max-span=30h -budget=22m` | 1 | 8 | 30 h | 1,155 | 1.49 GiB (1,528 MiB) |
| rr-ingest-jkhk7 | 16:55–17:17 | `-max-span=30h -budget=22m` | 1 | 9 | 30 h | 1,225 | 1.39 GiB (1,420 MiB) |
| rr-ingest-pjhpz | 17:17–17:39 | `-max-span=30h -budget=22m` | 1 | 10 | 29 h 15 m (to the newest file) | 1,236 | 1.39 GiB (1,418 MiB) |

After the last run `/v1/meta` reported generation 10 and `freshness_lag_s`
1,546 (26 min).

**Fixed cost per window: about 3.2 minutes.** A 6-hour window took 363 s on
average and a 24-hour one 879 s: 28.7 s per hour of input plus about 190 s
(3.2 min) per window, whatever its span: loading the previous segment and
state, merging, and writing about 150 MB of segment and state back. (The
3.4 min quoted on 2026-12-12 came from the rounded 6.2 and 14.6 min.) The
30-hour windows took longer than that line predicts (1,155–1,251 s against
about 1,050 s), as the index grew towards the full window.

**So 6-hour windows are the wrong size for a backlog.** With the default
budget of 22 minutes (the job's task timeout is 30 minutes; a new window
starts only if the time spent plus the longest window so far fits), a run of
6-hour windows fits 3 of them: 18 hours of input per 19-minute run. The
backlog was therefore run with `--args=incremental,-decoders=4,-max-span=30h,-budget=22m`
on each execution: one 30-hour window per 20-minute run, 4 runs to close
4.9 days. The 6-hour default stays for steady state, where each scheduled run
has 6 hours to cover (one window, about 6 minutes). After an outage the
default still catches up: each 6-hourly run gains 18 hours, a net 12.
Note the budget is checked only before a window starts; a window itself is
bounded by the 30-minute task timeout, and the 30-hour windows (up to 20.9
min) leave about 9 minutes of margin.

**Memory: 1.56 GiB peak in the cloud against the 2 GiB limit**, set by a
6-hour-window catch-up run (rr-ingest-4plx8); the local 2-day seed
(`cmd/ingest full`, 2026-12-03 to 12-05, dir source, `/usr/bin/time` maximum
RSS) peaked at **1.72 GiB** (1,799,308 KB), and the Phase 14 local full day
at 1.56 GiB with 4 decoders. Steady-state scheduled runs (section 5) peaked
at 1.27–1.34 GiB. No execution was killed for memory.

Caveats on the cloud figures:

- Monitoring samples container memory about once a minute (206 points over
  12 executions to 2026-12-13 15:14Z), so a spike shorter than that would
  not show; container memory is not the same measure as RSS.
- The metric has one series per job, not per execution (labels: `job_name`,
  `container_name` only). A point taken while two executions overlap is
  their average (31 points average two samples). The two overlapping
  3-file runs at 18:00Z on 2026-12-12 (rr-ingest-knt44, rr-ingest-dg9rf:
  under 4 minutes each, 2 and 4 samples, 113 and 151 MiB) are therefore not
  resolved; they are left out of the peak.

## 5. Scheduled runs (Phase 15, R20)

**Where measured: cloud.** Cloud Scheduler `rr-ingest-6h` (`0 */6 * * *`,
UTC) calls the Cloud Run Admin API `jobs.run` with an OAuth token of
`rr-scheduler`; every execution below was created by
`rr-scheduler@routerewind.iam.gserviceaccount.com` (the execution's
`run.googleapis.com/creator`). Default job arguments: 6-hour windows, budget
22 min. From the job's `published` log and Cloud Monitoring:

| execution | started (UTC) | gen | window up to | files | seconds | old objects deleted | code_version | peak memory |
| --- | --- | ---: | --- | ---: | ---: | ---: | --- | ---: |
| rr-ingest-knt44 | 2026-12-12 18:00 | 11 | 12-12 18:00 | 3 | 173 | 2 | fd0c514 | not resolved (above) |
| rr-ingest-ns8lc | 2026-12-13 00:00 | 12 | 12-13 00:00 | 27 | 395 | 2 | 2528725 | 1.31 GiB (1,337 MiB) |
| rr-ingest-64bz4 | 2026-12-13 06:00 | 13 | 12-13 06:00 | 27 | 379 | 2 | 2528725 | 1.34 GiB (1,367 MiB) |
| rr-ingest-mqbw2 | 2026-12-13 12:00 | 14 | 12-13 12:00 | 27 | 402 | 2 | 2528725 | 1.27 GiB (1,296 MiB) |

Four consecutive scheduled runs, each publishing the next generation (R20's
acceptance asks for three). Each 6-hour window (24 update files + 3 table
dumps) took 6.3–6.7 minutes, 22% of the 30-minute task timeout, and each run
deleted the 2 objects (segment, state) of the generation that fell out of
N-2: the bucket holds gens 12–14 (plus the hand-uploaded sample) after the
12:00Z run.

The 18:00Z run overlapped a manual execution started 80 s later
(rr-ingest-dg9rf) over the same window: the scheduled run committed gen 11
and the manual one logged `lost manifest race, exiting cleanly` and exited 0
having published nothing (R21, F2 path, live).

Freshness: at 2026-12-13 15:14Z `/v1/meta` reported generation 14,
`freshness_lag_s` 11,693 (3 h 15 m: the window ends at the 12:00Z run's
cutoff, and the next run is at 18:00Z), `stale: false`, `code_version` and
`server_version` 2528725. Between runs the lag is at most about 6 h plus a
run (≈ 6 h 7 m) plus the archive's publication delay, inside R36's 7 h 05 m.
