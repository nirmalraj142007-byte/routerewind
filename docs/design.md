# RouteRewind design notes

How raw RouteViews records become the origin history the index stores. Data:
University of Oregon RouteViews Project, CC BY 4.0.

## Origin

The origin of an announcement is the last ASN of its AS path (taken from
AS4_PATH when the path was sent with 2-byte ASNs). An announcement with an
empty path has no origin and counts as not announced. When the last path
segment is an AS_SET the origin is ambiguous; it is stored as the sentinel
`0xFFFFFFFE` (a reserved ASN), which behaves as a distinct value in origin
sets.

State is kept per peer: for each (peer, prefix) the origin that peer currently
announces, or nothing. What a reader sees for a prefix is the **union**: the
sorted set of distinct origins over the selected peers. A Change is written
only when the union changes. Set 0 is the empty set (withdrawn).

Add-path is not modelled: path identifiers are dropped, so the last record for
a (peer, prefix) wins, in updates and in table dumps.

## Peer selection

The rule below was written before the numbers and applied as written
(`results/day2-data.md`, section 5, has the numbers for route-views2 on
2026-11-28; a peer is noisy when its update count is more than 5x the median of
full-feed peers):

1. Full-feed = IPv4 prefix count >= 90% of the maximum IPv4 count seen in the day's first RIB (max here: 1120431, threshold 1008388).
2. Drop noisy peers (section 4).
3. Take the 10 peers with the most IPv4 prefixes; ties go to the lower ASN.
4. Fallback: if the projected 28-day E for those 10 peers is below 5000000 (section 6), use instead all full-feed peers excluding noisy peers, capped at 32 (most IPv4 prefixes first, ties by lower ASN).

The fallback applies; the 17 selected peers are in `data/peers.json`.
`rrtool day2 -all-full-feed` re-runs the selection with rule 4 alone.

## Alignment rule

For a requested window [`from`, `to`):

1. The window starts at the first RIB dump at or after `from`, the init dump.
   A dump at or after `to` does not count; without one there is no window.
2. State is initialised from that dump. Every entry is taken at the dump's
   nominal time (the one in its file name).
3. Update files whose start time is at or after the init dump and before `to`
   are applied, in time order.
4. Within them only records with init dump <= T < `to` are applied. Records
   stamped exactly at the init dump collapse with the baseline by the
   same-second rule.

Nothing is answered for the time between `from` and the init dump. A window
starting mid-file (10:07) therefore starts at the 12:00 dump with the 12:00
update file; one starting exactly at 10:00 starts at the 10:00 dump.

At every later dump the replayed state is compared with the dump and then set
to it (resync). Records stamped before the dump's nominal time are applied
before it, records stamped at or after that time follow it. A dump that does
not decode completely is not applied, because the missing part would look like
withdrawals. Changes a resync causes are stamped at the dump's nominal time,
although what caused them happened earlier.

Two properties of the files limit how exact this can be:

- A dump is not instantaneous: the entries of a route-views2 dump are stamped
  over about 17 seconds, and all are taken at the nominal time.
- A file's records may run past its nominal end. The route-views2 update file
  that starts at 23:45 on 2026-11-28 ends at 00:00:17 the next day, the same
  17 seconds, with 230 records of the selected peers stamped at or after
  midnight. Records stamped just after an init dump can so be in the preceding
  file, which rule 3 does not read; the next resync repairs what they changed.

### In ingest runs (Phase 11)

`cmd/ingest` (internal/ingest) must give the same bytes whether days 1..k+1
are built at once or day k+1 is added to the saved state of days 1..k (R10).
A run stops after a file, never inside one, so there the file is the unit:

- Rules 1-3 hold: the init dump is the first at or after `from`; files start
  at or after it.
- Rule 4 holds for the index, not for the reducer: every record of an applied
  file updates the reducer state, also one stamped at or after `to` (the
  00:00:17 spill above), because the cursor moves past the file and the record
  would never be read again. The segment's window ends at `to` exactly, and no
  event stamped at or after it is written into it: the Changes such records
  cause are kept in the state object as pending (state version 2) and are the
  first events the next generation indexes (`TestLateRecordsWaitForNextGeneration`;
  `ingest` asserts it before every publish).
- A dump is applied between files: after every update file that starts before
  it, before the one that starts at its time. Spilled records of the previous
  file so precede it even when stamped after its nominal time.
- The second is sealed at every file boundary: a record stamped at or before
  the last second of the previous file goes to the second after it, instead of
  joining a second that may already be in a published generation
  (`Reducer.Seal`).
- Retention: the published window starts at the cutoff max(window start,
  `to` - window days); each prefix keeps its last earlier state as an event at
  the cutoff (`index.Merge`).

The one-day tools (`rrtool reduce`, `day2`, `oracle`) follow rules 1-4 alone:
a dump is applied inside the record stream, before the first record stamped
at or after its time, and nothing is sealed. Checked against an ingest-built
segment, that differs in the seconds after each dump and file boundary (72 of
200,000 answers over 2026-11-07 and 2026-12-04, `results/raw/oracle/`).
By the times involved (`-align stream`, `*-segment-stream-diffs-local.txt`):
56 lie within 30 s after a dump, 10 within 2 s after a 15-minute file
boundary, and 6 are single-peer prefixes that flap where a dump's position
among spilled records changed an earlier event. `rrtool oracle -segment-dir`
therefore reduces with `-align ingest` (between files, sealed, as above) by
default, which gives 0 differences on both days; `-align stream` keeps the
earlier behaviour, which the day-2 evidence used. The ingest path is
unchanged.

## Same-second rule

Timestamps are whole seconds, so several changes of one prefix may share one.
Changes are held until the second ends (a record of a later second arrives, or
the input ends), and then:

- only the last state of a prefix within the second is written;
- a prefix that ends the second with the set it started with writes nothing;
- Changes are written in ascending prefix-id order.

A record stamped earlier than the current second joins the current second. So
for each prefix T is strictly increasing and adjacent sets differ.

## Session resets

When a selected peer's session leaves Established (a BGP4MP state change from
state 6 to another), every prefix that peer announces is withdrawn for that
peer at that second. Its routes return as it announces them again, or at the
next resync. A reset that leaves no state-change record in the data is only
repaired by a resync.

## Semantics

- Times are **collector receive time**: when the collector received the
  message, not when traffic moved or when the origin made the change.
- Times are **whole seconds**, UTC. Changes within a second are not ordered.
- Answers say what the selected peers of one collector announced to it. That
  is not ground truth about who holds an address.
- `peers_seen` is a **snapshot**: the number of selected peers that announced
  the prefix (with any origin) at the prefix's last origin-set change. It is
  not updated while the set stays the same, and it stays as it was when a
  prefix leaves and regains its set within one second.

## Benchmark rules (Phase 9)

These hold for every structure in `bench/` and `rrtool latency`: the index
(`rr`), B0' (`b0p`), B2b at k = 1k, 10k, 100k and 1M (`b2b-k…`), B2 (`b2`)
and B3 daily (`b3daily`).

- **One input.** `rrtool benchprep` reduces the first N days from one start
  day (RIB init, alignment, resync at every dump, flush) into one Change
  stream and one set table per size, saved in `$RR_BENCH_DIR` (gitignored).
  Every structure is built from that file. B3's daily snapshots come from the
  dumps the reducer read, with the same peers, chosen by the CAIDA median rule
  and interned into the same set table.
- **One query file per mix.** Seed 42, 1M queries, saved once per size. The
  headline is the pre-registered 70/20/10 mix, where "uniform over announced
  space" means uniform over announced prefixes, then over each prefix's
  addresses. A miss-heavy mix, in which every second query is an IPv4 address
  that no prefix announced at its time covers, runs as `BenchmarkLookupMiss`
  and is always labelled supplementary.
- **Set table.** Every structure builds its own copy of the same flat set table
  (offsets plus ASNs, the index's layout) inside its constructor, so every
  memory figure includes it once. Its own size is reported beside the totals.
- **Same answer work.** Every lookup returns the most specific announced
  prefix and resolves its set ID to the ASN slice, and every structure is
  called through the same function type.
- **Memory** is `metrics.MeasureBytes` (live-heap delta after two GCs) around
  the constructor, for every structure. bytes/event divides by E, the index's
  event count. Until peer counts exist, the index's figures are labelled
  "pre-final design"; up to Phase 9 "(no parent links / peer counts yet)",
  from Phase 10 "(parent links, no peer counts yet)".
- **B2** keeps one persistent bart version per second (the last event of the
  second; every event is still built by path copying). It runs at 1 and 3 days
  only. Its guard builds 10,000 events after the first second, measures the
  live-heap growth per event, and refuses with the extrapolated projection when
  that exceeds 60% of GOMEMLIMIT or physical RAM. A refusal is reported as
  "extrapolated (not measured)".
- **Run controls.** Warm-up before timing: 100,000 lookups, or 2 s in the Go
  benchmarks for structures that are too slow for that. Before timing, every
  exact structure is checked against the index's answers. No `-race` and no
  debug flags. The machine is recorded in `results/raw/machine.txt`, and every
  results file starts with `local · CPU · RAM · Go · GOMAXPROCS`.

## DDR-2 decision (Day 10)

- **bart's own size:** 27.1 MB for the full prefix set of the 1-day input
  (1,174,133 prefixes): the HeapAlloc delta of building only the LPM table,
  measured with `metrics.MeasureBytes`. Measured on the 2026-11-28 sample.
  On the pinned window (from 2026-11-07, measured 2026-12-07) it is 26.9 MB at
  3 days (1,167,270 prefixes) and 27.3 MB at 7 days (1,183,956 prefixes).
  28 days is not measured yet.
- **Time-aware lookup p99**, by the median of five runs of
  `rrtool latency -size 1d -n 1000000` (headline mix, p99 of 64-lookup batch
  means). The runs were pinned with `taskset -c 0-11` and `GOMAXPROCS=12`,
  after one warm-up run that is kept but not counted
  (`make latency-pinned`, `…-latency-1d-pinned-summary-local.txt`):

  | run | rr p50 ns | rr p99 ns | B0' p50 ns | B0' p99 ns |
  | --- | --- | --- | --- | --- |
  | pinned 1 | 474.9 | 1,396.0 | 2,074.7 | 6,418.0 |
  | pinned 2 | 400.0 | 907.6 | 1,388.9 | 2,157.0 |
  | pinned 3 | 388.0 | 809.9 | 1,351.0 | 2,145.9 |
  | pinned 4 | 386.9 | 764.6 | 1,465.3 | 2,292.7 |
  | pinned 5 | 358.8 | 756.8 | 1,380.9 | 3,006.6 |
  | **median p99** | | **809.9** | | **2,292.7** |

  The two earlier unpinned runs of 2026-12-05 are kept and listed, not
  counted: rr p50 423.7 / p99 5,794.8 ns and B0' p50 1,572.4 / p99 2,982.1 ns
  (`…-latency-1d-local.txt`); rr p50 305.4 / p99 663.3 ns and B0' p50 1,590.8 /
  p99 3,278.5 ns (`…-latency-1d-run2-local.txt`).
- **Caveats:** all runs are local, under WSL2, which shows a virtual topology
  (8 cores × 2 threads). Its CPUs 0–11 are therefore not certain to be the
  i5-13450HX's P-cores. The index in these runs is a pre-final design (it
  walks bart's Supernets, not `parent[]`).
- **Rule:** keep bart unless its index is > 150 MB or the time-aware lookup
  p99 is > 5 µs.
- **Decision: keep bart.** It uses 27.1 MB, against a limit of 150 MB, and
  the median p99 of the five pinned runs is 0.81 µs, against a limit of 5 µs.
  The same five-run series on the pinned window (2026-12-07,
  `…-latency-{3d,7d}-pinned-summary-local.txt`) gives a median p99 for rr of
  1,004.6 ns at 3 days and 764.0 ns at 7 days, and for B0' of 3,471.6 ns and
  2,974.4 ns. Both sizes stay within both limits.
  The decision is reopened if the final `-count=20` run at 28 days (R31)
  breaks either limit.
- **Phase 10 (2026-12-08): Lookup v2 over the prefix forest (DDR-10).**
  `bart.Lookup` then a walk of `parent[]`; still 0 allocs/op. The same
  five-run pinned series at 7 days (`…-2026-12-08-latency-7d-pinned-summary-local.txt`)
  gives a median p99 for rr of 489.3 ns (Phase 9: 764.0 ns) and for B0' of
  2,465.0 ns (Phase 9: 2,974.4 ns). B0' did not change, so about 17% of the
  difference is the machine on the day; rr improved about twice that. An
  interleaved same-process A/B of v1 and v2 on the 7-day index
  (`…-2026-12-08-forest-ab-local.txt`) gives the headline mix ~4% faster and
  the miss-heavy mix ~9% slower with the forest (a miss walks the whole chain
  through a separate array). Forest depth on real data (prefixes walked at
  most): 9 at 1, 3 and 7 days (`results/raw/forest/2026-12-08-depth-local.txt`).
  The decision stands: keep bart.
