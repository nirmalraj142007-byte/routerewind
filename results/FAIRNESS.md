# Fair baselines checklist (Phase 9R)

Pre-benchmark review of the Phase 8 baselines against `docs/blueprint.md` §10
("Fair baselines") and DDR-8. Reviewed at commit `7cbd2af` by an AI reviewer
(Claude) that did not write the code. No code was modified. This is **not** the
human outside reviewer of §10, so the circularity audit must not mark any row
"reviewed" on the strength of this file.

**Verdict: not ready to benchmark.** 3 PASS, 9 FAIL. The B0' lookup structure
itself is fair and correct. Most failures are a missing harness; the real
defects are in B2b's memory layout and in how memory is measured.

PASS means the code or a committed artefact shows the rule is met. A rule that
nothing implements or records yet is FAIL.

## Status after the Phase 8 fairness fixes (2026-12-03)

The review below is kept as written at `7cbd2af`. Fixes made since are marked
in place: **FIXED** with the commit, or **scheduled: Phase 9** for work that
belongs to the benchmark harness. Nothing has been benchmarked or timed, and
`results/raw/bench/` is still empty, so the verdict stays **not ready to
benchmark**.

| Required fix (list at the end) | Status |
| --- | --- |
| 1. Measurement out of the constructors | **FIXED** in `d86f08b`: `internal/metrics.MeasureBytes`, no `runtime.GC()` in any constructor, `Bytes` methods removed |
| 2. Harden `MeasureBytes` | **FIXED** in `d86f08b`: keeps `build` and its captured inputs alive to the second reading, errors on a delta ≤ 0 (M4 reproduced, see below) |
| 3. Set-table accounting | **FIXED** in `54b07f5`: every structure builds its own copy of the same flat set table inside its measured constructor; the table's own size is reported beside the totals |
| 4. Compact the B2b log | **FIXED** in `d86f08b` (layout differs from the one proposed, see B1) |
| 5. Drop dead B2b checkpoints | **FIXED** in `d86f08b` |
| 6. One benchmark harness, saved query files | **FIXED** in `54b07f5`: `bench/`, `rrtool benchprep` |
| 7. Equalise answer work | **FIXED** in `54b07f5`: every structure resolves the answer to its ASNs inside the timed lookup (`bench.Lookup`) |
| 8. Warm-up, `make bench`, `machine.txt` | **FIXED** in `54b07f5` |
| 9. B2b `k` sweep and frontier | **FIXED** in `54b07f5` |
| 10. B2 | **FIXED** in `54b07f5` |
| 11. Baselines through the real-data oracle | **FIXED** in `d86f08b` (test) and `54b07f5` (`rrtool oracle` checks B0', B2b k = 1k and 10k, and B2) |
| 12. Query mix | **FIXED** in `54b07f5`: the pre-registered 70/20/10 mix stays the headline, defined as uniform over announced prefixes; a miss-heavy mix (half misses) runs as a labelled supplementary benchmark (`BenchmarkLookupMiss`) |
| 13. Label the index's state; stale comments | **FIXED** in `54b07f5`: index memory is labelled "pre-final design (no parent links / peer counts yet)"; both comments corrected |
| 14. Note in `PREDICTIONS.md` | **FIXED**: "Addendum 2026-12-03" |

## Status after Phase 9 (2026-12-05)

Every checklist and strawman row that was FAIL is now PASS, except the two
`PREDICTIONS.md` rows: they describe how the predictions were registered and
cannot be fixed in code. The open review items are settled as follows. The
full rules are in `docs/design.md` under "Benchmark rules (Phase 9)".

- **Set table (M2, M3):** every structure builds its own copy of the same flat
  set table inside its measured constructor. The table is 0.7 MB on the real
  day and is reported separately. B3's sets are interned into the stream's
  table, so construction order no longer matters.
- **Answer work:** every lookup resolves its answer to the ASN slice.
- **Query mix:** the 70/20/10 mix is the headline, defined as uniform over
  announced prefixes. A miss-heavy mix (half misses) runs separately and is
  labelled supplementary.
- **Index state:** index memory is labelled "pre-final design (no parent links /
  peer counts yet)" in every output.

**Deviations:**

- *(Superseded 2026-12-07, see "Status after Phase 9 completion".)* Only the 1-day size was measured. Benchmarks ran on the 2026-11-28 sample,
  and the files for 3 and 7 days are not downloaded, so those sizes are
  reported as skipped with the reason, not estimated.
- The query files live in `$RR_BENCH_DIR` (gitignored) with the inputs, not in
  `results/raw/queries-{size}.bin`. Seed and count are recorded in every
  results file.
- At k ≥ 100k, B2b is timed for fewer than 1M lookups (a 60 s cap per
  structure, with the count reported).
- The circularity audit's "reviewed" mark still needs the outside reviewer.

## Status after Phase 9 completion (2026-12-07)

The pinned 28-day window is fetched (`data/lock.json`, 3063 files, `83632d3`;
`make fetch-verify`: 3063/3063 OK). Every size now starts on the window's
first day, **2026-11-07** (`BENCH_FROM`), so 1d was measured again on that
day, and 3d and 7d were measured for the first time. Same rules, harness and
machine as on 2026-12-05. The only change is the Makefile's `BENCH_FROM`. The
first deviation above ("only the 1-day size was measured") no longer
applies. The 2026-12-05/06 files stay committed and are from the 2026-11-28
sample. Their query sums are in
`results/raw/bench/queries-sha256-2026-11-28.txt`.

| size | window | E (events) | P (prefixes) |
| --- | --- | --- | --- |
| 1d | 2026-11-07 | ≈ 1.20M † | not recorded |
| 3d | 2026-11-07 .. 11-09 | 1,399,534 | 1,167,270 |
| 7d | 2026-11-07 .. 11-13 | 1,729,694 | 1,183,956 |

† 1d E is only approximate: rr's bytes ÷ bytes/event from the raw benchmark
file (61.65 MB ÷ 51.26). Pinned latency runs, which print exact E and P, were
done at 3d and 7d only.

Evidence: `results/raw/bench/2026-12-07-pinned-local.txt` (raw, `-count=10`),
`…-pinned-benchstat.txt`, and `…-latency-{3d,7d}-pinned-*-local.txt` (`make
latency-pinned`: one warm-up, then 5 runs with `taskset -c 0-11`,
`GOMAXPROCS=12`). All are `local`. The machine record differs from 2026-12-05
in one line only: power was on mains (`online=1`), not on battery.

**B2** (per-event copy-on-write, 1d and 3d only, R43). The memory guard did
not refuse at either size, so both are measured, not extrapolated. At 7d it
is not run, by rule.

| size | B2 MB | rr MB | B2 / rr | B2 p99 (median of 5) | rr p99 (median of 5) |
| --- | --- | --- | --- | --- | --- |
| 1d | 227.9 MiB (benchstat) | 58.79 MiB | 3.9× | — | — |
| 3d | 1,374.7 MB | 63.3 MB | **21.7×** | 2,885.5 ns | 1,004.6 ns |

Both measurements give the same 3d ratio: the Go benchmark (1.281 GiB ÷
60.40 MiB) and `rrtool latency` (all 5 runs identical). On 2026-11-28, B2
held 673.7 MiB at 1d. B2's size depends on how many distinct seconds hold
events, so a different first day changes it a lot.

**B2b frontier** (memory vs latency). Memory is the same in every run, and
p99 is the median of the 5 pinned runs:

| size | k | MB | × rr MB | p99 ns | × rr p99 |
| --- | --- | --- | --- | --- | --- |
| 3d | 1k | 164.4 | 2.60 | 5,763.7 | 5.7 |
| 3d | 10k | 103.0 | 1.63 | 29,079.6 | 28.9 |
| 3d | 100k | 80.9 | 1.28 | 277,546.2 | 276 |
| 3d | 1M | 69.0 | 1.09 | 1,140,749.9 | 1,136 |
| 7d | 1k | 307.3 | 4.61 | 5,678.8 | 7.4 |
| 7d | 10k | 160.5 | 2.41 | 27,789.7 | 36.4 |
| 7d | 100k | 108.1 | 1.62 | 240,613.4 | 315 |
| 7d | 1M | 74.5 | 1.12 | 1,681,106.2 | 2,200 |

k = 100k and 1M were timed for fewer than 1M lookups (60 s cap; counts in
each file). **Memory-matching k: none at any size.** Even k = 1M, with one
checkpoint table plus the log, stays above rr (1.09× at 3d, 1.12× at 7d). So
P6 still has no qualifying point. Small k grows fastest with the window
(k = 1k: 2.60× rr at 3d, 4.61× at 7d), because the checkpoint count grows with
E.

Caveats as before: WSL2, local only, and rr is a pre-final design (no parent
links / peer counts yet).

## Checklist

| # | Item | Result | Evidence | Reason |
| --- | --- | --- | --- | --- |
| 1 | Same `[]reduce.Change` stream used as input for every structure (`index.Index`, B0', B2b, B2, B3) | **PASS (fixed in `54b07f5`)** — reworded: one `[]reduce.Change` stream and set table per size feed `index.Build`, B0', B2b and B2; B3 is built from the dumps and peer set behind that same stream (`bench/structs.go` `Structures`, `cmd/rrtool/benchprep.go` dump tap) | `internal/index/index.go:117`, `internal/baseline/mapslices.go:25`, `checkpoint.go:41`; `snapshot.go:40`; `perevent.go:1-5` | `Build`, B0' and B2b accept the same type, but no harness feeds them one stream, B2 does not exist, and B3 is built from `[]mrt.RIBEntry` (right under §10, which wrongly worded item 1 does not allow for). |
| 2 | Same saved query files (`results/raw/queries-{size}.bin`) and RNG seed across all structures | **PASS (fixed in `54b07f5`)** — `rrtool benchprep` saves `queries-{size}.bin` (seed 42, 1M) once per size in `$RR_BENCH_DIR` (gitignored, not `results/raw/`), and every structure in `bench_test.go` and `rrtool latency` loads that file | `internal/querygen/file.go:32`, `:92`; `generate.go:22`; no `results/raw/queries-*.bin`; no non-test caller of `Generate`, `Save` or `Load` | The seeded generator and file format exist, but no query file has been saved and nothing loads one into any structure. |
| 3 | B0' built with exact slice capacities | **PASS** | `mapslices.go:31-60` (count pass, `make(..., 0, st.count)`), `:62-81`; `baseline_test.go:138-142` | Both passes apply the same drop rules, and on the real day (probe below) total `cap - len` over all slices was 0. |
| 4 | B0' probes only present prefix lengths, longest first | **PASS** | `mapslices.go:48-59`, `:84-95`, `:124-129` | Presence is recorded per family from prefixes that hold events, lists are built descending, and `Lookup` iterates only those (25 IPv4 lengths, /32 to /8, on the real day). |
| 5 | B2b `k` swept over {1k, 10k, 100k, 1M} plus memory-matching `k`, reported as a frontier | **PASS (fixed in `54b07f5`)** — k ∈ {1k, 10k, 100k, 1M} in every benchmark; the frontier and the memory-matching check are in `results/raw/bench/*-latency-*-local.txt` (no k reaches the index's memory, stated there) | `checkpoint.go:41` (`k` parameter); `baseline_test.go:53`, `:97` (k = 1, 7, 64, 1000, correctness only) | No sweep harness or frontier output exists, and the layout below puts a memory floor under B2b that no `k` can get past. |
| 6 | B2 at 1 and 3 days only, with out-of-memory guard and `extrapolated` labels | **PASS (fixed in `54b07f5`)** — `baseline.NewPerEvent` with the 10,000-event guard; runs at 1d and 3d only; a refusal is reported as "memory guard refused, extrapolated (not measured)" | `perevent.go:1-5` | The file holds only the package comment, so there is no B2, guard or label (the blueprint schedules it for Day 10). |
| 7 | Same `index.Event` (8 B, pointer-free) and shared interned `Set` IDs across structures | **PASS (fixed in `d86f08b`)** | `index.go:22`; `mapslices.go:16` (B0' uses it); `checkpoint.go:15-20` (B2b does not); `snapshot.go:95-96` | B0' complies and all structures use `uint32` set IDs, but B2b logs a 48 B `cpEvent` containing a `netip.Prefix` (with a pointer), six times the size of `index.Event`. |
| 8 | Memory measured by one shared helper (`baseline.MeasureBytes`) for every structure | **PASS (fixed in `d86f08b`; M2 fixed in `54b07f5`)** — `bench.Structure.Measure` applies `metrics.MeasureBytes` to every structure, the index included | `mem.go:9-23`; `mapslices.go:26`, `checkpoint.go:45`, `snapshot.go:44`, `:133`, `:176-187`; no `MeasureBytes` call for `index.Index` | The three baselines call it inside their constructors, nothing measures the index, and what each number includes differs (see M1-M4). |
| 9 | `GOMAXPROCS` and machine specs recorded in `results/raw/machine.txt` | **PASS (fixed in `54b07f5`)** — `rrtool machine` writes it on every `make bench` | `results/raw/` has only `day2/`, `fuzz/`, `oracle/`, `reduce/` | The file does not exist. |
| 10 | No debug or `-race` flags during benchmark runs | **PASS (fixed in `54b07f5`)** — `make bench` runs `go test -run=^$ -bench=. -benchmem -count=$COUNT -timeout 0 ./bench`, no `-race` | `Makefile` has no bench target; `make test` uses `-race` | No benchmark command exists whose flags could be checked or recorded. |
| 11 | Warm-up before timing | **PASS (fixed in `54b07f5`)** — 100,000 untimed lookups per structure before timing, in the benchmarks and in `rrtool latency` | only benchmark is `internal/index/index_test.go:268` (index, tiny synthetic input) | No baseline benchmark or warm-up step exists. |
| 12 | B0 linear scan (`internal/oracle`) used only as the correctness oracle | **PASS** | `cmd/rrtool/oracle.go:86-90`; `baseline_test.go:33-35`; no speed-up figure in `README.md` or `results/*.md` | Every use compares answers; `results/raw/oracle/` prints oracle and index wall times side by side, so `make results` must never divide them. |

## Strawman hunt

| Sign | Result | Evidence and note |
| --- | --- | --- |
| B0' grows slices by `append` without exact capacity | **PASS** | `mapslices.go:54`, `:78`. Exactness relies on both passes seeing the same order. |
| B0' probes all 33/129 lengths | **PASS** | `mapslices.go:124-128`. |
| B0' `Lookup` allocates where the index does not | **PASS** | `mapslices.go:114-163`; `baseline_test.go:144-153` asserts 0. Probe: 0 allocs for both B0' and the index. |
| B2b replays more than [checkpoint, t] | **PASS** | `checkpoint.go:130-157`: starts at the last checkpoint with `t <= query`, stops at the first later event, so at most `k` events. |
| Different query files or seeds | **PASS (fixed in `54b07f5`)** | Item 2. |
| Memory measured differently | **PASS (fixed in `d86f08b` and `54b07f5`)** | Item 8, M1-M4. |
| Baseline does work the index skips | **PASS (fixed in `d86f08b` and `54b07f5`)**: M1 in `d86f08b`; B2b now skips the 516 B array when there is nothing to replay, and every structure resolves ASNs | M1: baseline constructors force 4 GCs; `index.Build` forces none. B2b also zeroes a 516 B `[129]uint32` on every lookup (`checkpoint.go:143`), IPv4 and no-replay cases included (minor). |
| B2b configured to lose | **PASS (fixed in `d86f08b`)** | B1, B2 below. |

### Memory and build-time measurement

- **M1. Forced GC inside constructors.** `MeasureBytes` runs `runtime.GC()`
  four times (`mem.go:10-16`) inside `NewMapSlices`, `NewCheckpoint`,
  `SnapshotFromRIB` and `NewSeries`. Any `Build` benchmark of a baseline would
  time those collections; the index would not pay them. The probe counted 4
  forced GCs for one `NewMapSlices` call on 10 changes.
  **FIXED** in `d86f08b`: the helper is `internal/metrics.MeasureBytes`, called by
  the caller around any constructor (`TestMeasureBytes_Structures` applies it
  identically to `index.Build`, B0', B2b and B3); no constructor collects.
- **M2. Set table accounting is undefined.** `index.Build` copies the origin
  sets into `SetOff`/`ASNs` (`index.go:209-235`), so measuring it includes
  them. B0' and B2b measurements do not, as they store only IDs. This
  penalises the index (about 0.66 MB on the real day).
- **M3. B3 charges interner growth to whichever snapshot sees a set first**
  (`snapshot.go:95`, inside the measured closure). `Series.Bytes` in Daily mode
  sums only the chosen snapshots (`snapshot.go:182-185`), so the figure depends
  on construction order. Per-snapshot figures and `Series.Bytes` are gone
  (`d86f08b`); how the harness charges B3's interner belongs with M2, still open.
- **M4. A failed measurement is silent.** `mem.go:19-21` returns 0 for a
  non-positive delta and `baseline_test.go:132-134` only logs it. The helper
  also does not keep the input alive itself. The probe did **not** reproduce
  an under-count from a dying input, so this is hardening, not an observed error.
  **FIXED** in `d86f08b`, and it was a real error: measuring B3 on the committed
  fixture inside a closure that captured the RIB entries gave a negative delta,
  because the entries died during the measurement. `MeasureBytes` now keeps
  `build` (and so what it captures) alive to the second reading and returns an
  error for a delta ≤ 0.

### B2b

- **B1. 48 B per logged event.** The prefix is repeated in every `cpEvent`
  (`checkpoint.go:15-20`) although a prefix table plus a 4 B ID would do. On
  the real day even `k` = 1M (2 checkpoints) retained 87.9 MB, 1.40 times the
  retained bytes of the current `index.Index` measured with the same helper. So
  "any `k` needed to match RouteRewind's memory" cannot be satisfied, and P6
  ("B2b at memory ≤ RouteRewind's") would have no qualifying point.
  **FIXED** in `d86f08b`: each logged event is now the index's own 8 B
  pointer-free `index.Event` (T since base, Set). Each prefix is stored once in
  a pointer-free table (two `uint64` words and a length byte), and the log
  carries the prefix ID and the next-event link in two parallel `uint32`
  arrays, so a logged event costs 16 B in all, with no pointer. The arrays are
  sized to the deduplicated count. Rapid and real-fixture oracle tests: 0
  mismatches. Retained bytes on the real day have not been re-measured.
- **B2. Checkpoints that can never be selected.** The window opens with
  1,172,918 baseline changes all stamped `base`. A checkpoint is kept every `k`
  events regardless (`checkpoint.go:94-100`), and the binary search
  (`:130-139`) always takes the last of several with equal `t`.
  **FIXED** in `d86f08b`: a checkpoint at the same second as the previous one
  replaces it, so checkpoint times strictly increase (asserted in the rapid
  and real-fixture tests, and `TestCheckpointDropsDeadPoints`); answers are
  unchanged. Probe at `7cbd2af`:

| k | checkpoints | never selectable | bytes retained | bytes in dead ones |
| --- | --- | --- | --- | --- |
| 1,000 | 1,289 | 1,172 | 132.3 MB | 7.1 MB |
| 10,000 | 129 | 117 | 103.5 MB | 0.70 MB |
| 100,000 | 13 | 11 | 93.9 MB | 0.05 MB |
| 1,000,000 | 2 | 1 | 87.9 MB | < 1 kB |

- `events` is preallocated to `len(changes)` (`checkpoint.go:58`), not the
  deduplicated count. Slack was 0 on reducer output, so it did not matter here.
- bart's persistent API (`InsertPersist`, `DeletePersist`, `checkpoint.go:88-93`)
  is used as intended: each call returns a new version and older ones stay valid.

### The reverse: what flatters or penalises the index

| Effect | Direction | Evidence |
| --- | --- | --- |
| `index.Index` has no `Parent` forest and no `PeersSeen`, both in the §6 design (about 4 B per prefix and 1 B per event) | **Flatters index memory** | `index.go:32-51` vs blueprint §6 |
| `index.Lookup` returns the origin ASN slice and decodes the prefix; baselines return only a set ID | Penalises the index slightly | `index.go:292-298`; `mapslices.go:154-160` |
| Set table counted for the index only | Penalises index memory | M2 |
| Every query address lies in an ever-announced prefix, so there are almost no long misses, which are B0''s worst case (all present lengths probed) | Penalises the index | `generate.go:95-106` |
| "70% uniform over announced space" is implemented as uniform over prefixes, then over addresses. This weights long prefixes, which B0' hits early | Penalises the index; deviates from or reinterprets §10 | `generate.go:95-102` |
| `Lookup` is documented as allocating through `Supernets`; the probe and `BenchmarkLookup` (`-benchtime=1000x`) show 0 allocs/op | Stale comment | `index.go:260-261`; `index_test.go:266-267` |

Query generation is deterministic in (index, seed) (`generate.go:87-89`,
`:105`; `generate_test.go:60-76`). It reads only the prefix set, nesting and
event counts from the index.

## Correctness of the baselines

- B0' and B2b (k = 1, 7, 64, 1000) are checked against the oracle with rapid
  (`baseline_test.go:27-114`, 1,000 checks); B3 on a hand-made two-day case
  (`:175-354`).
- The real-data checks (`TestOracle_RealFixture`, `rrtool oracle`) run only the
  index, so no committed evidence shows the baselines on real data.
  **FIXED** in `d86f08b` for the committed test: `internal/baseline`
  `TestOracle_RealFixture` runs B0' and B2b (k = 64, 1k, 10k) on the same
  window and 10,000 queries as the index's, 0 mismatches. The fixture has 631
  events, so k = 1k and 10k keep only the checkpoint at base and k = 64 keeps
  two. `rrtool oracle` still runs only the index.
- Probe on the real day: 100,000 queries (50,000 `Differential` seed 1 plus
  50,000 `Generate` seed 1) gave **0 mismatches** for B0', B2b k = 1,000 and
  B2b k = 10,000. The day has no IPv6 prefixes, so this covers IPv4 only.

## `results/PREDICTIONS.md`

| Check | Result | Evidence | Reason |
| --- | --- | --- | --- |
| Committed before any benchmark result (R45) | **PASS** | commit `a1c00c7` precedes `7cbd2af`; no `results/bench/` or `results/raw/bench/` | No benchmark result is committed. |
| P1-P15 match blueprint §10 | **PASS** | `PREDICTIONS.md:8-22` | Same fifteen predictions. |
| Header claim "before any benchmark code is written or run" | **FAIL** → noted in "Addendum 2026-12-03" | `PREDICTIONS.md:3`; `internal/index/index_test.go:268` (present since `c8f8ac1`) | `BenchmarkLookup` already existed. |
| Every prediction is blind | **FAIL** → noted in "Addendum 2026-12-03" | `PREDICTIONS.md:8`, `:26`; `results/day2-data.md` (`4522063`, 2026-12-01) | P1 (5-30M) was registered after E had been projected at 3,246,432, which already falls below it. |

## How the probe was run

`local`, 13th Gen Intel i5-13450HX, a throwaway copy of `7cbd2af` with
temporary test files, real route-views2 data for 2026-11-28 reduced with
`data/peers.json` (1,288,862 changes, 1,174,133 prefixes). These are
diagnostics for this review. The probe code and output are not committed, they
are **not benchmark evidence**, and no README number may cite them. No baseline
was timed.

## Notes for the outside reviewer

Please look hardest at four judgement calls. First, B2b: is a replay log with a
prefix table and 16 B pointer-free records the version you would ship, and would
you also want checkpoints stored more cheaply than persistent `bart` tables?
Second, B0': it is `map[netip.Prefix][]Event` with exact capacities and
present-length probing; would you tune it further (for example separate IPv4
maps keyed by `uint64`), given that RouteRewind's own claim rests on beating it?
Third, the query mix has essentially no misses and picks prefixes, not address
space, uniformly; say which you consider representative. Fourth, memory: the
index measured today lacks the parent forest and peer counts of the final
design, so do not accept an index memory figure taken before they exist unless
it is labelled as such. The real day used here is IPv4 only. B3 holds one
independent `bart` table per dump, as §10 specifies, and its Daily mode takes
the upper median when a day has an even number of dumps (`snapshot.go:170`).

## Required fixes before benchmarking

1. **Move measurement out of the constructors.** Remove `MeasureBytes` from
   `NewMapSlices`, `NewCheckpoint`, `SnapshotFromRIB` and `NewSeries`; call it
   from one harness around every constructor, including `index.Build`.
2. **Harden `MeasureBytes` use.** Keep the input alive across the second
   reading (`runtime.KeepAlive`), and fail on a result of 0 or less.
3. **Define set-table accounting.** Intern all sets before any measurement, then
   either add the same set-table bytes to every structure or subtract
   `SetOff`/`ASNs` from the index. State which in the results table.
4. **Compact the B2b log.** Store each prefix once in a table and make the event
   `{T, PrefixID, Set, NextIdx uint32}` (16 B, pointer-free); keep the oracle
   tests green. Allocate it at the deduplicated length.
5. **Drop dead B2b checkpoints.** Of consecutive checkpoints with equal `t`,
   retain only the last (this also removes the empty one at `base` when baseline
   events exist). Answers must not change.
6. **Write one benchmark harness** that builds every structure from the same
   `[]reduce.Change` and sets, generates each query file once with a recorded
   seed into `results/raw/queries-{size}.bin`, and has every structure `Load`
   that file. Build B3 from the dumps and peer set behind the same stream, and
   reword checklist item 1 to say so.
7. **Equalise answer work.** Either every structure resolves the set ID to its
   ASNs inside the timed loop or none does.
8. **Add the run controls:** warm-up before timing; a `make bench` target
   without `-race` or debug flags; `results/raw/machine.txt` with CPU, RAM, OS,
   Go version, governor, power and `GOMAXPROCS`.
9. **Add the B2b sweep** over k = 1k, 10k, 100k, 1M plus the `k` closest to
   RouteRewind's memory (state plainly if none reaches it), reported as a
   frontier table.
10. **Implement B2** for 1 and 3 days with the memory guard and `extrapolated`
    labelling.
11. **Run B0' and B2b through the real-data oracle checks** (extend
    `TestOracle_RealFixture` and `rrtool oracle`) and commit the output.
12. **Settle the query mix before any timing:** weight the 70% bucket by address
    space, or record "uniform over announced prefixes" as the definition. Decide
    on a miss share now too, not after seeing results.
13. **Label the index's state.** Add `Parent` and `PeersSeen` before taking a
    final memory number, or mark earlier ones "pre-forest, without peer counts".
    Correct the allocation comments at `index.go:260-261` and
    `index_test.go:266-267`.
14. **Append a dated note to `results/PREDICTIONS.md`** (without editing the
    predictions) saying that P1 was not blind and that `BenchmarkLookup` already
    existed.
