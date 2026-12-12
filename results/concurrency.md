# Concurrency evidence (R18, R26, R53, V25)

**Where measured: local.** 13th Gen Intel Core i5-13450HX, 16 logical CPUs,
7.6 GiB RAM, Ubuntu 26.04.1 under WSL2 (Hyper-V guest: timings include the VM),
Go 1.27.4, GOMAXPROCS=16, on mains power (`online=1` in the machine record).
Nothing here was measured in the cloud.

Raw files:

- `results/raw/concurrency/2026-12-10-speedup-local.txt` (decode speed-up, `make bench-ingest`)
- `results/raw/concurrency/2026-12-10-ingest-day-local.txt` (whole-day ingest, wall and peak RSS)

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
here (14.7 min on the job's 2 vCPU, measured on 2026-12-12), so a job that
has fallen days behind cannot catch up in one 30-minute run. With `RR_JOB=1`
the job publishes 6-hour windows (`-max-span 6h`), each its own generation,
for as long as `-budget 22m` allows (it starts a window only if the time
spent plus the longest window so far fits), so every run gains several
windows and every finished window stays published.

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
pipeline cancellation, `internal/ingest/pipeline_test.go`.
