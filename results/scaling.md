# Scaling from 1 to 28 days

`local`: WSL2, i5-13450HX, 7.6 GiB RAM, Go 1.27.5, GOMAXPROCS=16, GOMEMLIMIT=5GiB, on mains, G-Mode off, Balanced
plan, 2026-12-29. Written by hand from the final run, `results/raw/bench/2026-12-29-final-{local,benchstat}.txt`
(`make bench SIZES=1,3,7,14,28 COUNT=20 LABEL=final`), and at 28 days also from `…-latency-28d-final-local.txt` and
`…-enrich-28d-final-local.txt`. Everything here is measured. The B2b memory guard refused no k at any size.

**Sizes.** Each is the *first* N days from 2026-11-07, not a suffix of the window as blueprint §10 says.

## The main comparison: rr against a trie over plain slices (2027-01-02)

Until 2027-01-02 rr was compared with B0' only. B0' turned out to be slow for a reason that has little to do with the
design: its map key. That comparison is no longer used as a claim; its numbers stay in the tables. Two stronger baselines were registered before they were
written (`PREDICTIONS.md`, addendum 2027-01-02) and then measured beside rr and B0':

- **B0-trie:** rr's own bart trie and parent links, with an ordinary Go slice of events per prefix.
- **B0-map32:** B0' with one map per IPv4 prefix length, keyed by a plain 32-bit number.

28 days, one session, 20 rounds with the order rotated, medians. `local`, same laptop, on mains, G-Mode off (as the
operator reports it), Balanced plan. p50 and p99 are medians of 5 runs of `rrtool latency`; **p99 is the p99 of
64-lookup batch averages, with no HTTP**.

| | rr | **B0-trie** | B0-map32 | B0' |
| --- | --- | --- | --- | --- |
| Time per lookup, headline mix | 295.7 ns | **335.9 ns (1.14×)** | 364.7 ns (1.23×) | 1,696 ns (5.7×) |
| Time per lookup, miss-heavy mix | 216.7 ns | **219.5 ns (no difference shown, p = 0.57)** | 458.8 ns (2.1×) | 2,409 ns (11.1×) |
| p50, headline mix | 282.5 ns | **339.6 ns** | 355.3 ns | 1,613.6 ns |
| p99, headline mix | 494.2 ns | **620.5 ns (1.26×)** | 561.5 ns (1.14×) | 2,400.9 ns (4.9×) |
| Memory | 95.5 MB | **99.9 MB (1.05×)** | 108.3 MB (1.13×) | 168.2 MB (1.76×) |
| Heap the garbage collector must scan | 24.6 MB | **63.4 MB (2.6×)** | 77.9 MB (3.2×) | 137.4 MB (5.6×) |
| Mark CPU of one forced collection | 18.7 ms | **41.8 ms (2.2×)** | 24.2 ms (1.3×) | 64.7 ms (3.5×) |
| Lookups/s, 16 goroutines at full speed | 16.2 M | **16.5 M** | 17.4 M | 6.8 M |
| GC mark CPU at equal load (5 runs, `gc.md`) | 17.5 s | **31.8 s (1.81×)** | not measured | see `gc.md` |

- **Most of the gap to B0' was B0' itself.** Cheaper keys and events kept side by side take it from 1,696 to 365 ns
  with no trie at all. How much each of the two changes gives was not measured.
- **The trie matters most on misses,** where a map has to try every prefix length: 2.1× against B0-map32.
- **rr's flat arrays make a lookup 14% faster on the headline mix and no faster on misses.** At full speed on 16
  goroutines rr is not ahead at all: both variants answered slightly more lookups per second.
- **rr's advantage is less work for the garbage collector, and the layout.** It leaves 2.6× less to scan than B0-trie,
  and at equal load it needs 1.81× less mark CPU, 2.0% against 3.5% of all CPU time (`gc.md`). That does not make pauses
  shorter or throughput higher.
- **The layout:** rr's arrays are what a segment file holds, so a server reads the timelines and parent links into place
  without rebuilding them. Only the bart table is rebuilt (164 ms at the median on Cloud Run, `coldstart.md`). This is by
  design; loading was not timed against a variant.
- rr's 95.5 MB includes each prefix and a peer count per event, which the variants leave out. rr also does slightly
  more work per lookup, returning the peer count and the gap flag.

**Limits.** **B0-trie and B0-map32 were measured only at 28 days,** so nothing is known about how they compare at other
sizes. **Nobody outside this project has reviewed any of the baselines;** the project wrote them all. The rows for heap
to scan, one forced collection and full speed are one reading each: one process, rr first, 20 s of load (`gc.md` has five
runs for B0-trie). GC at equal load was not measured for B0-map32. Compare times inside this session only: rr was 11% faster here
than in the final run below. The session script was first tried at 1 day, outside `results/`, so rough 1-day timings
were seen before this session; the variants were not changed after that.

Raw: `results/raw/bench/2027-01-02-a9-28d-{local,benchstat}.txt`, `…-a9-28d-session-local.log`,
`…-latency{,-miss}-28d-a9-run{1..5}-local.txt`, `results/raw/gc/2027-01-02-a9-28d-local.txt`. Against the oracle:
0 mismatches in 100,000 queries each at 28 days (`results/raw/oracle/2027-01-02-bench-28d-local.txt`)
and on one day, start and end times included (`…/2026-11-07-baselines-local.txt`).

## Lookup time and memory, final run (2026-12-29)

Median time per lookup of 20 runs (headline mix, in process, no HTTP) and retained memory. **B3 daily is not exact**:
it answers from one snapshot a day.

B0-trie was measured at 28 days only, in the session of 2027-01-02, where rr took 296 ns.

| days | events | rr | B0-trie (other session) | B0' | B2b k=1k | B2b k=1M | B2 | B3 daily (not exact) |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | 1,202,840 | 276 ns, 67.5 MB | not measured | 1,632 ns, 144.6 MB | 2.26 µs, 90.8 MB | 525 µs, 65.8 MB | 798 ns, 239.0 MB | **177 ns, 27.5 MB** |
| 3 | 1,399,534 | 302 ns, 69.4 MB | not measured | 1,653 ns, 146.2 MB | 2.69 µs, 164.4 MB | 746 µs, 69.0 MB | 1,315 ns, 1,375.0 MB | 329 ns, 81.3 MB |
| 7 | 1,729,694 | 327 ns, 73.2 MB | not measured | 1,771 ns, 149.0 MB | 3.30 µs, 307.3 MB | 1,381 µs, 74.5 MB | not run (R43) | 428 ns, 188.7 MB |
| 14 | 2,418,914 | 324 ns, 79.9 MB | not measured | 1,735 ns, 154.7 MB | 3.42 µs, 560.4 MB | 1,520 µs, 100.7 MB | not run (R43) | 474 ns, 377.3 MB |
| 28 | 4,085,727 | 331 ns, 95.5 MB | 336 ns, 99.9 MB | 1,709 ns, 168.2 MB | 3.86 µs, 1,123.0 MB | 1,714 µs, 153.2 MB | not run (R43) | 610 ns, 755.6 MB |

- **rr grows slowly:** 28 times the days cost 20% more time per lookup and 41% more memory.
- **B0' is not a fair measure of rr's speed.** Most of its distance from rr is its slow map key: see the main comparison
  above, where better baselines come within 1.14× and 1.23×.
- **The memory saving is per prefix, not per event:** between 1 and 28 days each added event cost the index 9.7 bytes
  and B0' 8.2, so the saving shrinks as the window grows.
- **B3 daily beats rr at 1 day,** in time (0.64×) and memory (0.41×), but it is not exact: it cannot see a change
  between two snapshots. It gives a different origin for 0.57% of the 28-day headline queries (`results/staleness.md`).
  From 3 days on it is slower and larger than rr, since it keeps one table per day.
- **B2b** trades memory for time. Small k grows with the window (k = 1k: 11.8× the index's memory at 28 days, 11.7× its
  time); large k replays up to k events per lookup. At 28 days no k reaches the index's memory.

## Tail latency at 28 days

`rrtool latency`, one run, 1,000,000 lookups per structure. **p99 here is the p99 of 64-lookup batch averages, local,
with no HTTP**: lookups are timed 64 at a time and each batch's time is divided by 64, so a single slow lookup is
smoothed out. The true per-lookup p99 is not measured.

| | p50 | p99 (64-lookup batch averages) | Memory | Target (R31) |
| --- | --- | --- | --- | --- |
| rr | 321.8 ns | 617.8 ns | 95.5 MB | p50 ≤ 1 µs, p99 ≤ 5 µs: **met**, for p99 on batch averages |
| B0-trie (other session, where rr had 282.5 and 494.2 ns) | 339.6 ns | 620.5 ns | 99.9 MB | |
| B0' | 1,513.6 ns | 2,150.8 ns | 168.2 MB | |
| B3 daily (not exact) | 558.0 ns | 807.5 ns | 755.6 MB | |

## Bulk

**4.31 million (IP, time) pairs per second** on 8 workers at 28 days (median of 20 runs, 4.16 to 4.38). **This excludes
HTTP and JSON.** It times the function `POST /v1/enrich` calls, with GOMAXPROCS=8. The served figure is in
`results/load.md`: on Cloud Run's one vCPU a bulk request of 10,000 pairs took 301.87 ms at p99 (handler time), over
its 250 ms target.

## Allocations (R48)

| Operation | Allocations | Bytes |
| --- | --- | --- |
| One lookup, every structure, every size | 0 | 0 |
| Bulk request of 10,000 pairs, 28 days | 109,326 (about 11 per pair) | 6.1 MB |
| Detector over 1 / 3 / 7 / 14 / 28 days | 79 / 124 / 138 / 153 / 172 | 42 / 46 / 63 / 81 / 172 MB |

The detector takes 23.6 ms over 1 day and 70.6 ms over 28 (medians of 20).

## Limits

- One laptop under WSL2, on a power plan that lets the clock change. The 20 runs of a structure follow each other, so a
  slow drift of the machine would hit one structure and not another.
- Tail latency was measured at 28 days only in this run, and once.

## Earlier results: Phase 19 (2026-12-22)

Kept as reported then (10 runs per size). Its comparison with B0' is superseded by the main comparison above. The final run is within 8% of it on rr's median time and identical on memory.
Whether G-Mode was on that day was not recorded. The 28-day tail latency then: rr p50 311.5 ns and p99 573.5 ns, B0'
1,479.4 and 1,997.6 ns (p99 of 64-lookup batch averages, local, no HTTP).

`local`: WSL2, i5-13450HX, 7.6 GiB RAM, Go 1.27.5, GOMAXPROCS=16, GOMEMLIMIT=5GiB, on mains, 2026-12-22.
Written by hand from `results/raw/bench/2026-12-22-scaling-{local,benchstat}.txt` (`make bench SIZES=1,3,7,14,28
COUNT=10 LABEL=scaling`) and `…-latency-{1d,3d,28d}-local.txt`. Everything here is measured. The B2b memory guard
refused no k at any size.

**Sizes.** Each is the *first* N days from 2026-11-07, not a suffix of the window as blueprint §10 says; 1, 3 and 7
days existed in that form. The 14-day input was cut from the 28-day one (`bench.Truncate`); cutting 1, 3 and 7 days
the same way gives the existing files byte for byte.

Median time per lookup of 10 runs (headline mix) and retained memory:

| days | events | rr | B0' | B2b k=1k | B2b k=1M | B2 |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | 1,202,840 | 294 ns, 67.5 MB | 1,742 ns, 144.6 MB | 2.43 µs, 90.8 MB | 537 µs, 65.8 MB | 843 ns, 239.0 MB |
| 3 | 1,399,534 | 322 ns, 69.4 MB | 1,679 ns, 146.2 MB | 2.76 µs, 164.4 MB | 760 µs, 69.0 MB | 1,300 ns, 1,375.0 MB |
| 7 | 1,729,694 | 303 ns, 73.2 MB | 1,695 ns, 149.0 MB | 3.12 µs, 307.3 MB | 1,281 µs, 74.5 MB | not run (R43) |
| 14 | 2,418,914 | 310 ns, 79.9 MB | 1,709 ns, 154.7 MB | 3.53 µs, 560.4 MB | 1,506 µs, 100.7 MB | not run (R43) |
| 28 | 4,085,727 | 329 ns, 95.5 MB | 1,682 ns, 168.2 MB | 4.05 µs, 1,123.0 MB | 1,734 µs, 153.2 MB | not run (R43) |

- **Every structure makes 0 allocations per lookup** at every size.
- **rr against B0'.** Both binary-search a prefix's own timeline, so both are flat: with 3.4 events per prefix at 28
  days, log m is tiny. The index's 5.1× to 5.9× comes from finding the prefix (one trie lookup and a walk to its
  covers, against one hash probe per prefix length present), not from the binary search.
- **Memory against B0'** falls from 2.14× to 1.76×, and will go on falling: between 1 and 28 days each added event
  cost the index 9.7 bytes and B0' 8.2. The saving is per prefix, not per event.
- **B2b** trades one for the other. Small k grows with the window (k = 1k: 11.8× the index's memory at 28 days, 12×
  its time); large k replays up to k events per lookup. At 28 days no k reaches the index's memory.
- **Whole table at one instant** (DDR-1's cost, W18): median 3.97 ms for 1,207,450 prefixes on one goroutine
  (`2026-12-22-fulltable-local.txt`). This is set ids into an array, in cache-friendly order, not a rendered table.
- **Go changed** from 1.27.4 to 1.27.5 since the 2026-12-07 results, and the index gained peer counts, so compare
  sizes within this file, not across dates.
