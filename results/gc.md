# GC study: the index against B0-trie and B0' (R47)

## Main comparison: rr against B0-trie at equal load (2027-01-02)

**rr needs 1.81× less mark CPU than B0-trie for the same load, in all 5 runs.** B0-trie is rr's own bart trie over plain Go
slices, the strongest baseline so far (`results/scaling.md`). In shares of all CPU time that is 2.0% against 3.5%.

**It does not make anything faster.** Pauses at equal load are the same, and at full speed B0-trie answers as many lookups
as rr or slightly more, in all 5 runs.

Medians of 5 runs, 28 days, 2.0 M lookups/s on 16 goroutines for 60 s:

| Equal load | rr | B0-trie | B0-trie / rr | Every run agrees? |
| --- | --- | --- | --- | --- |
| **Mark CPU in 60 s** | 17.53 s (14.80 to 18.60) | 31.79 s (31.38 to 33.56) | **1.81×** | yes |
| of it on otherwise idle CPUs | 8.19 s | 17.64 s | 2.15× | yes |
| **GC share of all CPU** | 1.99% | 3.47% | 1.74× | yes |
| GC cycles | 243 | 244 | 1.00× | |
| **Pause p99** | 1.31 ms | 1.31 ms | 1.00× | no: shorter in 1, equal in 3, longer in 1 |
| Longest pause | 1.84 ms | 5.24 ms | 2.86× | no: shorter in 3, equal in 1, longer in 1 |

| Other phases | rr | B0-trie | B0-trie / rr |
| --- | --- | --- | --- |
| Heap to scan | 24.6 MB | 63.4 MB | 2.57× |
| Mark CPU of one forced collection | 17.6 ms | 41.3 ms | 2.34× |
| Full speed: lookups per second | 16.77 M | 17.15 M | 1.02× |
| Full speed: mark CPU per million lookups | 34.1 ms | 52.4 ms | 1.54× |

- **Why:** the two heaps are nearly the same size (131 and 136 MB with the queries), so both are collected equally often,
  and each collection has less to scan in rr. Against B0' the heap sizes differ, which hid this.
- **The prediction was too low:** 1.3× (1.1–1.6×) was expected. By the rule set beforehand the advantage is not "small"
  (`PREDICTIONS.md`, addendum 2027-01-02 (b)).
- **How much it matters:** 1.5% of 16 CPUs here, and about two thirds of the difference in mark CPU ran on CPUs that had
  nothing else to do. On a server with one busy CPU that idle time does not exist; that case was not measured.

**Limits.** 28 days only, one laptop under WSL2, in-process lookups with no HTTP. Nobody outside this project has reviewed
the baseline. Pause figures are upper edges of histogram buckets.

`local`, same laptop, Go 1.27.5, GOMAXPROCS=16, default GOGC, on mains, G-Mode off (as the operator reports it), Balanced
plan. Five processes of `rrtool gcstudy -size 28d -dur 60s`, runs 1, 3 and 5 with rr first, 2 and 4 with B0-trie first;
none was invalid or repeated. Raw: `results/raw/gc/2027-01-02-b0trie-28d-summary-local.txt`, its five run files and the
session log.

## Against B0' (2026-12-29)

`local`: WSL2, i5-13450HX, 7.6 GiB RAM, Go 1.27.5, GOMAXPROCS=16, on mains, G-Mode off, Balanced plan, 2026-12-29.
28 days (the first 28 from 2026-11-07), 4,085,727 events. Five runs of `rrtool gcstudy -size 28d -struct rr,b0p -dur
60s`, one process each. Runs 1, 3 and 5 measured rr first; runs 2 and 4 measured B0' first. All five are shown, none
was left out or repeated. Written by hand from `results/raw/gc/2026-12-29-final-summary-local.txt`, which sums up the
five files `2026-12-29-final-run*-local.txt`.

**In short.**

- **At equal load, rr's pauses are longer than those of B0'.** Pause p99 is 1.31 ms against 1.05 ms (medians of 5),
  1.25× as long, and longer in 4 of 5 runs, whichever structure went first. The median pause (0.33 against 0.23 ms)
  and the longest one (3.15 against 1.57 ms) are longer in all 5 runs.
- **One collection is cheaper for rr:** 2.2× in wall time and 3.5× in mark CPU.
- **Total GC cost at equal load is about the same:** 1.11× less mark CPU, not the 5× predicted (P4, **missed**).

## Equal load: both serve 2.0 M lookups/s for 60 s

| | | run 1 | run 2 | run 3 | run 4 | run 5 | median |
| --- | --- | --- | --- | --- | --- | --- | --- |
| **Pause p99**, ms | rr | 1.31 | 1.57 | 1.05 | 1.57 | 1.31 | **1.31** |
|  | B0' | 1.05 | 1.05 | 1.31 | 0.92 | 0.92 | **1.05** |
| Longest pause, ms | rr | 7.34 | 8.39 | 3.15 | 3.15 | 3.15 | **3.15** |
|  | B0' | 5.24 | 1.83 | 1.57 | 1.57 | 1.57 | **1.57** |
| Pause p50, ms | rr | 0.33 | 0.33 | 0.33 | 0.39 | 0.39 | **0.33** |
|  | B0' | 0.23 | 0.23 | 0.23 | 0.23 | 0.26 | **0.23** |
| GC cycles in 60 s | rr | 243 | 243 | 245 | 243 | 242 | **243** |
|  | B0' | 158 | 157 | 156 | 156 | 157 | **157** |
| Mark CPU in 60 s, s | rr | 17.80 | 17.97 | 15.81 | 18.03 | 17.94 | **17.94** |
|  | B0' | 18.95 | 20.80 | 19.70 | 20.13 | 19.91 | **19.91** |
| GC share of CPU, % | rr | 2.02 | 2.03 | 1.80 | 2.04 | 2.04 | **2.03** |
|  | B0' | 2.05 | 2.24 | 2.13 | 2.18 | 2.15 | **2.15** |

## Full speed: 16 goroutines, as fast as they can, for 60 s

Each lookup allocates a 256-byte response. The two do not serve the same load here: rr answers 2.3× as many lookups.

| | | run 1 | run 2 | run 3 | run 4 | run 5 | median |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Lookups, millions/s | rr | 16.98 | 16.83 | 15.27 | 16.61 | 17.12 | **16.83** |
|  | B0' | 7.27 | 6.77 | 7.17 | 7.43 | 7.35 | **7.27** |
| **Pause p99**, ms | rr | 0.46 | 0.46 | 1.57 | 0.46 | 0.46 | **0.46** |
|  | B0' | 0.66 | 0.66 | 0.52 | 0.66 | 0.52 | **0.66** |
| Longest pause, ms | rr | 3.67 | 2.62 | 12.58 | 3.15 | 3.67 | **3.67** |
|  | B0' | 0.79 | 1.83 | 1.83 | 3.15 | 1.83 | **1.83** |
| GC share of CPU, % | rr | 4.29 | 4.27 | 4.22 | 4.18 | 4.29 | **4.27** |
|  | B0' | 3.57 | 3.37 | 3.54 | 3.53 | 3.61 | **3.54** |
| Mark CPU per million lookups, ms | rr | 33.97 | 34.12 | 35.19 | 34.07 | 33.70 | **34.07** |
|  | B0' | 74.21 | 74.96 | 74.67 | 71.73 | 74.28 | **74.28** |

At full speed rr's pause p99 is the shorter one in 4 of 5 runs, but its longest pause is longer in 4 of 5 (equal in
run 4).

## Idle: forced collections

| | | run 1 | run 2 | run 3 | run 4 | run 5 | median |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Scannable heap, MB | rr | 24.61 | 24.71 | 24.61 | 24.71 | 24.61 | **24.61** |
|  | B0' | 137.43 | 137.30 | 137.43 | 137.30 | 137.43 | **137.43** |
| Forced `runtime.GC()`, median, ms | rr | 3.29 | 3.37 | 3.28 | 3.55 | 3.28 | **3.29** |
|  | B0' | 7.47 | 7.26 | 6.72 | 6.99 | 7.84 | **7.26** |
| Mark CPU per collection, ms | rr | 16.63 | 18.10 | 21.32 | 19.53 | 19.26 | **19.26** |
|  | B0' | 58.54 | 66.90 | 62.04 | 67.18 | 68.28 | **66.9** |

## What it shows

Under the same load the total GC cost is about the same, because Go starts a collection when the heap has doubled: the
index's heap is smaller, so it is collected 1.5 times as often (243 cycles against 157). Against B0', "pointer-free
arrays save GC CPU" must not be claimed for a server at default GOGC, and neither must "shorter pauses". What can be
claimed is cheaper collections and a smaller heap. Against B0-trie, whose heap is about as large as rr's, GC CPU is saved
(see the top of this file); shorter pauses are not.

## Limits

- **Why rr pauses longer was not investigated.**
- Pause figures are upper edges of the runtime's histogram buckets, so nearby runs show the same value and small
  differences are not resolved. There are two pauses per cycle: at equal load a run's p99 rests on about 490 pauses
  (rr) or 310 (B0').
- The index is not pointer-free as a whole: its arrays are, but bart's prefix table is a tree of nodes, and nearly all
  of the 24.6 MB is that table.
- The equal-load phase leaves most CPUs idle, and the runtime marks on idle CPUs: 8.2 s (rr) and 9.2 s (B0') of the
  mark CPU is such idle time (medians).
- One laptop under WSL2. In-process lookups, no HTTP.

## Earlier result: Phase 19 (2026-12-22)

Kept as reported then. It was one run, and it overstated the gap in equal-load pause p99: 2.10 against 0.92 ms (2.3×),
where the five runs above give 1.31 against 1.05 ms (1.25×). Whether G-Mode was on that day was not recorded.

`local`: WSL2, i5-13450HX, 7.6 GiB RAM, Go 1.27.5, GOMAXPROCS=16, on mains, 2026-12-22. One run per phase.
Generated by hand from `results/raw/gc/2026-12-22-local.txt` (method, control and per-second samples there), which
`go run ./cmd/rrtool gcstudy -size 28d -struct rr,b0p -dur 60s` writes. 28 days, 4,085,727 events.

| | rr | B0' | B0' / rr |
| --- | --- | --- | --- |
| Scannable heap (what the collector must read) | 24.6 MB | 137.4 MB | 5.59× |
| Forced `runtime.GC()`, median / p90 | 3.61 / 4.07 ms | 7.58 / 8.38 ms | 2.10× / 2.06× |
| Mark CPU per forced collection | 18.6 ms | 64.7 ms | 3.48× |
| **Flat out:** lookups per second (256-byte response each) | 16.16 M | 7.11 M | 0.44× |
| GC share of CPU | 4.37% | 3.70% | 0.85× |
| Mark CPU per million lookups | 35.3 ms | 78.2 ms | 2.22× |
| **Equal load, 2.0 M lookups/s:** mark CPU in 60 s | 18.5 s | 20.0 s | **1.08×** |
| GC cycles | 243 | 156 | 0.64× |
| GC share of CPU | 2.11% | 2.16% | 1.03× |
| Pause p99 / longest | 2.10 / 10.5 ms | 0.92 / 1.6 ms | 0.44× / 0.15× |

**What it shows.** One collection is 2 to 3.5 times cheaper with the flat arrays. Under the same load the total GC
cost is about the same, because Go starts a collection when the heap has doubled: the index's heap is smaller, so it
is collected 1.6 times as often. The pre-registered prediction (P4, at least 5× less mark CPU under the same load)
**missed**. "Pointer-free arrays save GC CPU" must not be claimed for a server at default GOGC. What can be claimed
is cheaper collections and a smaller heap.

**Limits.**

- The index is not pointer-free as a whole: its arrays are, but bart's prefix table is a tree of nodes, and nearly
  all of the 24.6 MB is that table.
- The index's pauses were longer in both load phases' maximum and in the equal-load p99. This is one run under
  WSL2; the cause was not investigated.
- The equal-load phase leaves most CPUs idle, and the runtime marks on idle CPUs: 8.6 s (rr) and 9.3 s (B0') of the
  mark CPU is such idle time.
