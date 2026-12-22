# Pre-registered predictions (V33)

Committed before any benchmark code is written or run. Where the review and
author recomputation disagree, both are registered.

| # | Prediction |
| --- | --- |
| P1 | E over 28 days (Day-2 peer set): 5–30M; if < 5M, the all-full-feed-peers fallback applies |
| P2 | Lookup p99 vs B0' at 28 days: review 1.5–5× faster; my estimate 1–3× |
| P3 | Memory vs B0': review 2–4× less; my estimate 0.8–1.3× (§5) |
| P4 | GC mark CPU vs B0' under the same load: ≥ 5× less |
| P5 | Allocations per lookup: 0 for RouteRewind and B0' |
| P6 | B2b at memory ≤ RouteRewind's: p99 ≥ 10× slower |
| P7 | B2 at 3 days: ≥ 20× RouteRewind's memory (measured) |
| P8 | In-process p50 ≤ 1 µs, p99 ≤ 5 µs; bulk ≥ 2M lookups/s on 8 cores |
| P9 | Detector: hijack /24s at rank ≤ 10 under DDR-13; N between 100 and 100,000 |
| P10 | Start delta vs 11:05:41 ≤ 60 s; end delta ≤ 300 s vs \~12:55 |
| P11 | 2-hourly snapshots: the 12:00 dump shows AS10297; off by up to \~65 min (12:55 → 14:00) |
| P12 | Replay agreement ≥ 99.9% |
| P13 | Cloud: cold start p99 ≤ 6 s; warm p99 ≤ 25 ms; swap-window p99 ≤ 1.5× steady; 429s = 0 in the ramp; peak swap memory ≤ 850 MiB |
| P14 | Decode speed-up ≥ 3× at 4 workers, ≥ 5× at 8 |
| P15 | Daily-snapshot error < 0.1% over the query mix; > 50% for queries inside the hijacked /24s during the hijack |

What would embarrass me (kept and updated): RouteRewind within 1.2× of B0' on latency, memory and GC at once (then ship B0' and say so); the hijack ranked worse than 50th; replay agreement < 99%; the hijack not visible at all.

Measured on Day 2/4: E per day = 115944 (excluding 1172918 baseline changes; projected 28-day E = 3246432).

## Addendum 2026-12-03

P1–P15 above are unchanged. Two corrections to how they were registered, from
the Phase 9R review (`results/FAIRNESS.md`):

- **(a) A benchmark existed already.** The header says the predictions were
  committed "before any benchmark code is written or run". That is not quite
  true: a small index micro-benchmark, `BenchmarkLookup` in
  `internal/index/index_test.go` (tiny synthetic input, `-benchtime=1000x`),
  existed from commit `c8f8ac1`. No baseline had been benchmarked, and no
  benchmark result has been committed.
- **(b) P1 was not blind.** P1 (E over 28 days: 5–30M) was written after
  `results/day2-data.md` (`4522063`, 2026-12-01) had projected 28-day E at
  3,246,432, below its range. P1 is kept as written, but it must not be
  counted as a blind prediction.

## Results 2026-12-07 (Phase 9, 1/3/7 days)

Predictions above are unchanged. Every result is `local` (WSL2, i5-13450HX,
`results/raw/machine.txt`), from the pinned window starting 2026-11-07.
Evidence: `results/raw/bench/2026-12-07-*`. Tables are in
`results/FAIRNESS.md`, under "Status after Phase 9 completion".

| # | Outcome | Evidence |
| --- | --- | --- |
| P7 | **Held, narrowly.** B2 at 3 days: 1,374.7 MB against rr's 63.3 MB, **21.7×**, measured (the memory guard did not refuse). The Go benchmark gives the same ratio (1.281 GiB ÷ 60.40 MiB). rr is the pre-final design (no parent links / peer counts yet), which flatters rr's memory and so inflates this ratio. Estimate, not measured: blueprint §6 adds about 4 B per prefix and 1 B per event (+4.7 MB + 1.4 MB at 3 days), which would make rr about 69.4 MB and the ratio about 19.8×, **below 20×**. P7 is scored again on the final index. | `2026-12-07-latency-3d-pinned-run{1..5}-local.txt`, `2026-12-07-pinned-benchstat.txt` |
| P6 | **Not testable yet.** No B2b k uses rr's memory or less: at k = 1M, B2b uses 1.09× rr's memory at 3 days and 1.12× at 7 days. At those points its p99 is 1,136× and 2,200× rr's. P6 is judged at 28 days. | same files, B2b frontier |

P2, P3 and P8 are judged at 28 days or on 8 cores and are not scored here.

## Results 2026-12-22 (Phase 19, 28 days)

Predictions above are unchanged. `local`, WSL2, i5-13450HX, Go 1.27.5, on mains; the index has its final layout
(parent links and peer counts). Tables: `results/scaling.md`, `results/gc.md`.

| # | Outcome | Evidence |
| --- | --- | --- |
| P2 | **Review's range held (1.5–5×); mine missed (1–3×).** Lookup p99 at 28 days: 573.5 ns against B0' 1,997.6 ns, **3.5× faster** (one unpinned run). | `2026-12-22-latency-28d-local.txt` |
| P3 | **Both missed.** 95.5 MB against 168.2 MB: **1.76× less**, below the review's 2–4× and above my 0.8–1.3×. | same |
| P4 | **Missed.** At an equal 2.0 M lookups/s, mark CPU is **1.08×** less, not ≥ 5×. Per forced collection it is 3.5× less, but the index's smaller heap is collected 1.6× as often. | `results/raw/gc/2026-12-22-local.txt` |
| P5 | **Held.** 0 allocations per lookup for both, at all five sizes. | `2026-12-22-scaling-benchstat.txt` |
| P6 | **Held where it can be tested; no point qualifies at 28 days.** Only k = 1M ever uses the index's memory or less: 0.97× at 1 day and 0.99× at 3 days, where its p99 is 1,498× and 1,823× slower. At 28 days k = 1M uses 1.60× the memory and its p99 is still 3,631× slower. | `2026-12-22-latency-{1d,3d,28d}-local.txt` |
| P7 | **Missed on the final layout, narrowly.** B2 at 3 days: 1,374.7 MB against 69.4 MB, **19.8×**, not ≥ 20×. This replaces the 21.7× of 2026-12-07, as that entry said it might. | `2026-12-22-latency-3d-local.txt` |
| P8 | **Latency half held:** p50 311.5 ns (≤ 1 µs), p99 573.5 ns (≤ 5 µs). **Bulk on 8 cores: not measured here.** | `2026-12-22-latency-28d-local.txt` |

"What would embarrass me" (within 1.2× of B0' on latency, memory *and* GC at once) did not happen: only GC under
equal load is within 1.2×.
