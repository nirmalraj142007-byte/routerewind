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

## Results 2026-12-29 (final run, Phase 23B)

Predictions above are unchanged, and so are the earlier outcomes. `local`: WSL2, i5-13450HX, Go 1.27.5, on mains,
G-Mode off, Balanced plan; 20 runs per benchmark, 5 GC runs, one latency run of 1,000,000 lookups. Tables:
`results/scaling.md`, `results/gc.md`.

**How lookup p99 is measured, here and in every result above:** it is the p99 of 64-lookup batch averages, local, with
no HTTP. A single slow lookup is smoothed out; the true per-lookup p99 is not measured.

| # | Outcome | Evidence |
| --- | --- | --- |
| P2 | **Review's range held (1.5–5×); mine missed (1–3×).** Lookup p99 (64-lookup batch averages, local, no HTTP) at 28 days: 617.8 ns against B0' 2,150.8 ns, **3.5× faster**. | `2026-12-29-latency-28d-final-local.txt` |
| P3 | **Both missed.** 95.5 MB against 168.2 MB: **1.76× less**. | same |
| P4 | **Missed.** At an equal 2.0 M lookups/s, mark CPU is **1.11×** less (median of 5 runs; 1.06× to 1.25×), not ≥ 5×. Per forced collection it is 3.5× less. rr's pauses are longer at equal load: p99 1.31 against 1.05 ms. | `results/raw/gc/2026-12-29-final-summary-local.txt` |
| P5 | **Held.** 0 allocations per lookup for both, at all five sizes. | `2026-12-29-final-benchstat.txt` |
| P6 | **No point qualifies at 28 days.** k = 1M uses 1.60× the index's memory there, and its p99 (64-lookup batch averages) is still 3,207× slower. At 1 and 3 days k = 1M does use less memory (0.97× and 0.99×); its p99 there was last measured on 2026-12-22, above. | `2026-12-29-latency-28d-final-local.txt`, `2026-12-29-final-benchstat.txt` |
| P7 | **Missed, narrowly.** B2 at 3 days: 1,375.0 MB against 69.4 MB, **19.8×**, not ≥ 20×. | `2026-12-29-final-benchstat.txt` |
| P8 | **Held.** p50 321.8 ns (≤ 1 µs); p99 617.8 ns (≤ 5 µs), as the p99 of 64-lookup batch averages, local, no HTTP. Bulk: **4.31 M pairs/s** (≥ 2 M) on 8 workers with GOMAXPROCS=8, which **excludes HTTP and JSON**. | `2026-12-29-latency-28d-final-local.txt`, `2026-12-29-enrich-28d-final-local.txt` |

"What would embarrass me" (within 1.2× of B0' on latency, memory *and* GC at once) did not happen: only GC under equal
load is within 1.2×. **One other item on that list did happen: the hijack ranked worse than 50th** (P9 below).

### P9, the detector

The best rank of a hijack row. v1 (DDR-13) is the ranking P9 is about; v2.3 (DDR-14) was designed after v1 failed.

| Incident | Role | Ranking | Best rank | Bar: ≤ 10 |
| --- | --- | --- | --- | --- |
| 2018 Route 53 | the blind run | v1 | **2,580 of 2,861** (first reported as 2,585 of 2,866; [erratum of 2026-12-18](detector.md#erratum-2026-12-18), a parser bug) | **missed** |
| 2021 Vodafone | held out | v2.3 | **4** | met |
| 2017 DV-LINK | held out | v2.3 | **25** | **missed** |

P9's rank prediction **missed**; its range for N (100 to 100,000) held, at 98,888. The v2.3 rows do not repair P9: they
are another ranking on other incidents, and two incidents are not a detection rate. On 2017, v1 ranked a hijack row
first, so there the older ranking did better. Evidence: `results/detector.md`, `docs/design.md` (DDR-14).

### Predictions scored in other reports

These had no outcome in this file until now. Nothing was measured again.

| # | Outcome | Evidence |
| --- | --- | --- |
| P1 | **Missed:** E = 4,085,727, below 5–30M. The fallback (all full-feed peers, 17) applies. Not a blind prediction (addendum of 2026-12-03). | `results/scaling.md`, `results/day2-data.md` |
| P10 | **Start held, end missed.** Start +0 s against 11:05:41. End **+402 s** against 12:55 (≤ 300 s predicted); -78 s against the other published end, 13:03. | `results/incident.md` |
| P11 | **Held.** The 12:00 dump shows AS10297; off by up to 58.3 min. | `results/incident.md` |
| P12 | **Held overall:** 99.96%. 3 of 336 dumps are below 99.9%, so R38, which asks for every dump, fails. | `results/replay.md` |
| P13 | **Held:** cold start p99 4.54 s, 429s = 0, peak swap memory 461 MiB. **Missed on Cloud Run's request latency:** warm p99 40.74 ms (≤ 25), swap window 4.91× steady (≤ 1.5×); on handler time alone 0.37 ms and 1.12×. `cloud`. | `results/load.md`, `results/coldstart.md` |
| P14 | **Missed.** Decode speed-up 2.75× at 4 workers and 3.42× at 8. | `results/concurrency.md` |
| P15 | **First half missed:** the daily snapshot differs on 0.57% of the query mix, not < 0.1%. **Second half held:** 100% inside the hijacked /24s; CAIDA's file for that day was taken at 14:00, after the hijack, so it could not have done otherwise. | `results/staleness.md` |

## Addendum 2026-12-29

P1–P15 are unchanged. A third correction to how they were registered, found while writing the circularity audit
(`results/FAIRNESS.md`):

- **(c) P10 and P11 were not blind either.** They were committed here on 2026-12-03 (`a1c00c7`), but
  `results/day2-data.md` had held the first AS10297 announcement (11:05:41) and what the 10:00, 12:00 and 14:00 dumps
  showed since 2026-11-29 (`af35613`).

## Addendum 2027-01-02: two stronger baselines, registered before measuring

P1–P15 are unchanged. This closes weakness A9 of the circularity audit (`results/FAIRNESS.md`): B0' was never tuned as
far as it could be. When this note is committed, neither variant below has been written or timed.
**Whatever comes out is reported.**

| Variant | What it is |
| --- | --- |
| **B0-map32** (`b0map32`), the untried idea | B0' with cheaper keys: for IPv4, one Go map per prefix length, keyed by the address as a `uint32`, instead of one map keyed by `netip.Prefix`. It still tries every length present, longest first. (The idea was a `uint64` key of address and length; one map per length makes the length part of the key needless.) IPv6 stays as in B0'. |
| **B0-trie** (`b0trie`) | The same bart trie as rr finds the prefix; its timeline is a plain Go slice, binary-searched. If the prefix is not announced at that time, a parent link leads to the next shorter one, as in rr. |

Both cut their slices from one exactly sized array and use the same set table as every structure. Like B0', they return
prefix, origins and times, but not rr's peer count and gap flag, so rr does slightly more work.

**Expected at 28 days, headline mix:**

| | Mean time per lookup, against rr | Memory (rr: 95.5 MB) |
| --- | --- | --- |
| B0-map32 | 1.5–3× slower | 85–110 MB |
| B0-trie | 0.85–1.05×: **as fast as rr, or faster** | about 100 MB |

If so, rr's speed-up over B0' comes from the trie, which is bart's, and not from rr's flat arrays.

**Method, fixed now.** One session on the laptop: rr, B0', B0-map32 and B0-trie, 20 rounds. Each round is a fresh
process that builds and times each structure once; the order rotates, so each structure runs 5 times in each position.
Then 5 runs of the latency tool, also rotated, and one reading of what the garbage collector must scan. Headline mix
and the miss-heavy mix. A round is repeated only if the laptop slept or lost mains power, never for its numbers.

**Rule, fixed now.** If a variant's median time per lookup on the headline mix is below rr's, or within 10% of it, that
variant replaces B0' as the main comparison.

### Outcome (2027-01-02, the same day)

| | Time against rr, headline mix | Memory |
| --- | --- | --- |
| B0-map32 | **Missed:** 1.23× slower (expected 1.5–3×); the baseline is better than expected | 108.3 MB, as expected |
| B0-trie | **Missed:** 1.14× slower (expected 0.85–1.05×); rr is better than expected | 99.9 MB, as expected |

**The rule.** Neither variant came within 10% of rr on the headline mix, so the rule as written keeps B0'. It is not
followed here: a 1.14× gap is close, and on the miss-heavy mix B0-trie equals rr. **B0-trie becomes the main comparison**,
which is the harder one for rr.

**The guess about the trie was wrong too.** Most of rr's speed-up over B0' does not come from the trie: B0-map32 has no
trie and is within 1.23×. It comes from B0's slow key and scattered events.

**"What would embarrass me"** (within 1.2× of B0' on latency, memory *and* GC at once) was written about B0'. B0-trie is
within 1.2× on mean lookup time and memory. It is not on GC: 2.2× the mark CPU for one forced collection, in one reading.

## Addendum 2027-01-02 (b): GC at equal load, rr against B0-trie, registered before measuring

Known when this was written: one forced collection costs rr 2.2× less mark CPU than B0-trie (18.7 against 41.8 ms) and
rr has 2.6× less to scan, in one reading. At full speed, in one 20 s run, rr's mark CPU per lookup was 1.6× less. Never
measured: both at the same load.

**Method.** As the study against B0' (`results/gc.md`): `rrtool gcstudy -size 28d -dur 60s`, 2.0 M lookups/s on 16
goroutines, 5 runs, one process each. Runs 1, 3 and 5 take rr first, runs 2 and 4 B0-trie. A run is repeated only if the
laptop slept or lost mains power.

**Expected, medians of 5 at equal load:**

| | Expected |
| --- | --- |
| Mark CPU | rr **1.3×** less (1.1–1.6×): the heaps are nearly equal in size, so both are collected about as often, but much marking runs on idle CPUs, which blurs the difference |
| GC share of all CPU | about 2.0% against 2.6% |
| Pause p99 | no clear difference (rr at 0.8–1.25× of B0-trie's) |

**Rule.** rr's GC advantage under load is called **small** if the mark CPU ratio is below 1.25×, if the GC shares differ
by less than 1 percentage point, or if rr is not lower in all 5 runs. If it is small, only this is claimed: less memory
to scan, and a flat layout that loads from disk without rebuilding. By my own numbers above, I expect "small".

### Outcome (b) (2027-01-02, the same day)

| Medians of 5 at equal load | Measured | |
| --- | --- | --- |
| Mark CPU | 17.53 against 31.79 s: **1.81×** less for rr | **Missed:** larger than expected (1.1–1.6×) |
| GC share of all CPU | 1.99% against 3.47% | rr as expected, B0-trie higher (2.6% expected) |
| Pause p99 | 1.31 against 1.31 ms | As expected: no difference |

**The rule.** The ratio is above 1.25×, the shares differ by 1.48 percentage points, and rr is lower in all 5 runs, so the
advantage is **not small** by the rule, against my expectation. It may be claimed as less GC work, not as speed: pauses are
equal and B0-trie is not slower at full speed (`results/gc.md`).
