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

In an ingest run, a resync dump that cannot be downloaded (5xx, 429, a
timeout, a network error or a body that keeps breaking off, after 3 attempts)
fails the run before anything is published, and the next run tries it again.
A dump missing upstream (404) is skipped with a warning, so that one never
published blocks nothing; it is not recorded in the published data, and once
the input cursor has passed it, it is not looked for again. (Until 2026-12-28
a failed download was skipped the same way.)

A download is told from a damaged file by its size. Fewer bytes than the
server announced (`Content-Length`, which the RouteViews archive sends) is a
broken download: retried, then the run fails, however the body ended. All of
the announced bytes of a file that is itself cut short or corrupt is a damaged
file: downloaded once more, then a coverage gap (a cut-off update file keeps its
verified blocks). With no size announced, a chunked body without its last chunk
or a reset connection is still a broken download; a body delimited only by the
connection's close that stops short cannot be told from a whole one, so it is
treated as a damaged file and recorded as a gap. (Until 2026-12-28 an update
file whose download kept breaking in its first or last few bytes was recorded
as a gap.)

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

## Known limitation: RouteViews records no session drops

RouteViews update files carry no BGP state changes: "Route Views does not dump
state messages in their Updates dumps" (Orsini, King, Dainotti,
[BGPStream](https://www-old.caida.org/publications/papers/2015/bgpstream-tr/bgpstream-tr.pdf),
CAIDA, 2015, footnote 6). A sample of 119 update files of the pinned window
agrees: 12,119,808 records, all UPDATEs. So the rule under Session resets never
applies to this data. A dropped peer's routes stay until the next table dump
removes them.

**Measured impact** (the three replay dumps below 99.9%, details in
[replay-investigation.md](../results/replay-investigation.md)):

| dump | peer | stale routes | prefixes that could answer with a wrong origin | stale for |
| --- | --- | --- | --- | --- |
| 2026-11-10 00:00 | AS3741 | 1,076,667 | 126 | 1 h 49 min |
| 2026-11-19 08:00 | AS6939 | 310,768 | 28 | 48 min |
| 2026-11-20 00:00 | AS3741 | 1,078,353 | 75 | 22 min |

- Most stale routes change no answer: another peer has the same origin.
- A wrong answer lasts at most about two hours (the dump interval), longer if a
  dump cannot be used. It is part of the recorded history: later ingest runs do
  not revise it.
- `peers_seen` can be one too high for longer than that. It is taken at the
  prefix's last origin-set change, so removing a stale route that leaves the set
  as it was does not correct it, and a set that changes while a route is stale
  counts the dropped peer.
- **A drop that starts and ends between two dumps is never removed from the
  history.** One measured case: AS3741, 2026-11-19 22:38 to 23:07. How many
  there are in the window is not measured.
- Replay agreement at every dump (R38) is FAIL: 3 of 336 dumps are below 99.9%.

### Future work (not built)

**Silence-based drop detection** in general: treating a peer as down after it
sends nothing for some time.

A narrower option: **when a dump lists a peer with zero routes, backdate the end
of that peer's routes to its last message before the silence.** It uses the dump
as the evidence that the peer was down, so a merely quiet peer is not affected.
It would not catch a drop that starts and ends between two dumps. It changes
history that may already be published (incremental ingest would have to hold
back or rewrite it), and the reference oracle would need the same rule. It
needs a full re-run of the correctness, benchmark and detector tests before its
results can be quoted.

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
(`rr`), B0' (`b0p`), its two stronger forms of 2027-01-02, B0-map32
(`b0map32`) and B0-trie (`b0trie`), B2b at k = 1k, 10k, 100k and 1M
(`b2b-k…`), B2 (`b2`) and B3 daily (`b3daily`). B0-trie is the main comparison
for rr's speed and memory (`results/scaling.md`).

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
  event count. Figures labelled "pre-final design" are of earlier index
  layouts: up to Phase 9 without parent links and peer counts, in Phase 10
  without peer counts. From Phase 19 on the figures include both.
- **B2** keeps one persistent bart version per second (the last event of the
  second; every event is still built by path copying). It runs at 1 and 3 days
  only. Its guard builds 10,000 events after the first second, measures the
  live-heap growth per event, and refuses with the extrapolated projection when
  that exceeds 60% of GOMEMLIMIT or physical RAM. B2b has the same guard at
  every k, sampled over ten checkpoints. A refusal is reported as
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
  At 28 days it is 27.8 MB (1,207,450 prefixes, measured 2026-12-22), and the
  time-aware lookup p99 is 573.5 ns (one unpinned run; 617.8 ns in the final
  run of 2026-12-29): both far inside the limits below.
- **Every lookup p99 in this section** is the p99 of 64-lookup batch averages,
  local, with no HTTP. It smooths out single slow lookups.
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
  breaks either limit. It did not (2026-12-29): p99 617.8 ns, on 64-lookup
  batch averages, local, no HTTP.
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

## DDR-14: ranking v2.3, its scoring and its bars (Phase 17B, 2026-12-18)

Fixed before any v2.3 run and before any held-out data is fetched or
opened. The design history (v2.0 to v2.3, failures included) is in
`results/raw/detector/design-log.md`. DDR-13 (`internal/detect/ranking.go`,
pre-registered) is unchanged and is reported alongside as v1.

**Ranking v2.3** (`internal/detect/ranking_v2.go`), over the conflicts that
began inside the window. Three signals, no fitted constants, then ties by
start, child and ancestor:

1. *Unrelated first.* A new origin (a child origin the ancestor lacks) and
   an ancestor origin are related if (a) some route of a selected peer
   originated by one passed through the other by the end of the spread
   window, or (b) CAIDA AS Relationships (serial-1) list one as the other's
   provider ("-1" lines; peer links do not count), or (c) CAIDA AS
   Organizations put both in one organisation.
2. *Novel first.* Some new origin was never seen under the ancestor
   (the ancestor or a prefix inside it) before the conflict began: not in
   the window before the start, and not in the lookback below.
3. *Spread, descending.* Selected peers carrying a new origin by the end of
   the start second plus W. W = 60 s is primary; 30 s and 120 s are reported.

**Novel lookback: N = 3 days for every window.** History = the last table
dump at or before (window start - 3 days), plus every update record from
that dump to the window start, selected peers, IPv4. N = 3 is the most the
pinned window gives all three ordinary days (2026-11-10 starts 3 days after
the pinned window's first day) without fetching outside it; it is the same
for every incident. N = 3 was fixed from that availability alone, before
any lookback code existed and before any run with a lookback: the 3-day
history fetches started 2026-12-18 13:00 UTC, the lookback code was written
from 13:11, and the first run with it was at 13:20. No other N was tried
to choose it. The only other value ever run is N = 0 (no lookback, which
is v2.2 as first defined), run after the v2.3 results to split the effect
of the lookback from CAIDA's; its training ranks at 60 s are 25 / 4 / 13
(v2.2) and 23 / 4 / 7 (v2.3 keys), against 7 / 1 / 2 with N = 3.

**CAIDA snapshot rule.** For each window, the latest snapshot whose archive
file timestamp precedes the window start; a snapshot CAIDA has withdrawn
does not count. If none exists, that source is absent for that window (it
relates nothing), the same rule for all.

| window | as-rel (serial-1) | as2org |
| --- | --- | --- |
| 2008-youtube | absent (the earliest files were produced in 2013) | absent (starts 2009-10) |
| 2018-route53 | 20180401 (2018-04-21) | 20180101 (2018-02-13) |
| 2020-rostelecom | 20200101 (2020-01-19); 20200201 and 20200301 are withdrawn by CAIDA | 20200101 (2020-01-31) |
| ordinary days | 20261101 (2026-11-05) | 20261101 (2026-11-07) |
| 2017-dvlink (held out) | 20171201 (2017-12-08) | 20170401 (2017-04-10) |
| 2021-vodafone (held out) | 20210401 (2021-04-07) | 20210101 (2021-04-02) |

Dates are archive timestamps (UTC). File names, URLs and SHA-256 are in
`data/lock.json`. The held-out as-rel files are not fetched yet; the
held-out as2org files were fetched only to fix the victim space below.

**Scoring (applies to every incident and to v1).** An incident's rank is
the best rank among the conflicts whose new origins contain the
ground-truth hijacker AS and whose child prefix equals or lies inside the
published victim space. Also reported: the median rank of those conflicts
and how many are in the top 50. The committed row rule of Phase 17
(`v2-incidents.json`) is still reported for comparison.

**Victim space** (`results/raw/detector/v2-victims.json`, fixed from the
cited sources before any v2.3 run, no hand edits): the prefixes the
sources list, plus the prefixes that victim ASNs originated in the
window's first table dump (selected peers). Victim ASNs = the ASNs the
sources state, plus every AS of every as2org organisation whose name
begins with an organisation the sources name (lower-cased alphanumeric
words), in the as2org snapshot chosen by the rule above, minus the
hijacker's own organisation. Known false matches are kept; a named
organisation with no match (Twitch, 2017) adds nothing.

**Bars, fixed before any held-out run.**

- Primary: v2.3 at 60 s puts each held-out incident (2017-dvlink,
  2021-vodafone) at best rank <= 10. Pass or fail per incident.
- Secondary (*added after training results*): each held-out incident's
  best rank is within the top 30 alerts, the number an operator could read
  in a day.
- Expectation: training put 3 of 3 in the top 10; held-out will likely do
  no better. (v2.3 was designed after seeing the training incidents, so
  its training result is in-sample.)
- The held-out result is a 2-incident test, not a detection rate.

**Training results under this scoring** (8 h windows, 32 selected peers;
best / median rank of the scoring conflicts / how many are in the top 50;
30 / 60 / 120 s; v1 has no window). Files:
`results/raw/detector/v2-<id>-v23-local.json` (v2.3 and v2.2 with the
lookback) and `…-v23-nolookback-local.json` (v1 and v2.2 as first defined).

| incident (scoring conflicts) | v1 (DDR-13) | v2.2 | v2.3 |
| --- | --- | --- | --- |
| 2018-route53 (5) | 2,580 / 2,582 / 0 | 25 / 27 / 5, same at every W | **7** / 9 / 5, same at every W |
| 2008-youtube (2) | 2,946 / 4,213.5 / 0 | 4 / 701, 719, 719 / 1 | **1** / 697.5, 717.5, 717.5 / 1 |
| 2020-rostelecom (5,713) | 3,755 / 9,918 / 0 | 72, 13, 13 / 3,121, 3,098, 3,077 / 0, 38, 38 | 59, **2**, 2 / 3,105, 3,082, 3,061 / 0, 49, 49 |

The 3-day lookback does most of the work for 2018 and 2008 (v2.2 with only
the lookback: 7 and 1 at 60 s); CAIDA does it for 2020 (v2.2 with only
CAIDA: 7; with both: 2). 2020 fails at 30 s (59): 30 s after 19:27:06 the
burst had reached 28 of 32 peers, and 58 unrelated, novel conflicts with
more peers (or as many and an earlier start) rank above it.


**Ordinary days** (2026-11-10, 11-19, 12-02; 24 h, 17 peers; v2.3 at 60 s;
`results/raw/detector/v2-day-<date>-v23-local.json`). Before CAIDA and the
lookback (v2.2) each day had 61-69 conflicts that were unrelated, novel and
seen by at least 16 of 17 peers; with v2.3 it is still 64, 51 and 58. CAIDA
relates most "unrelated" conflicts (unrelated at 60 s: 1,852 / 2,364 /
2,246 under v2.2, 612 / 448 / 841 under v2.3), but the ones left are the
fully visible, novel more-specifics that also rank first, so the top 20 is
still ordered by start time. Many are long-lived, and some new origins
recur across aggregates and days. They fit address leasing or
reassignment, or low-profile hijacks; without ground truth on these days
they cannot be told apart.

**Left out for time: RPKI and IRR.** ROAs and IRR route objects valid at the
hijack time are the next signal to add (Cloudflare's route-leak and hijack
detection uses both); they are new data sources and were not added in
Stage A.

**Held-out result (Stage B, 2026-12-18/19; a 2-incident test, not a
detection rate).** Fetched with the same rules (8 h window, 3-day lookback,
CAIDA as-rel 20171201 / 20210401 and as2org 20170401 / 20210101, peers by
the Day-2 fallback rule), run once each with v2.3 as registered (8174bbe).
Best rank of a scoring conflict / median / in the top 50, 30 / 60 / 120 s:

| incident (scoring conflicts) | v1 (DDR-13) | v2.2 | v2.3 | primary (<= 10 at 60 s) | secondary (<= 30) |
| --- | --- | --- | --- | --- | --- |
| 2017-dvlink (91) | 1 / 1,117 / 19 | 16, 25, 33 / 1,341 / 16 | 16, **25**, 33 / 1,290 / 16 | **FAIL** | pass |
| 2021-vodafone (14,126) | 16 / 68,092.5 / 1 | 3, 4, 4 / 46,956.5 / 1 | 3, **4**, 4 / 46,334.5 / 1 | **pass** | pass |

1 of 2 held-out incidents meets the primary bar (training: 3 of 3), as the
expectation said: held-out did no better. Notes, none of which changes the
result:

- 2017: AS39523's burst (04:43:26) ranks 2-9 under v2.3, but those
  prefixes belong to networks the cited sources do not name, so DDR-14
  does not count them; the committed row rule would give 2. The first
  scoring conflict is Google's 66.249.80.0/20 at 25 (seen by 31 of 32
  peers at 60 s, behind fully visible, unrelated, novel conflicts). v1
  (DDR-13) ranks a scoring conflict first on this incident and has more
  in the top 50 (19 against 16): here v1 beats v2.3.
- 2021: the scoring conflict at 4 is 2.19.108.0/22 (Akamai) with AS55410
  in its origin set at 13:48:59, inside the documented span; v2.3 ranks
  4-12 are all rows of that burst. Only 1 of 14,126 scoring conflicts is
  in the top 50 (median 46,334.5): the first alert is found, the extent
  of the leak is not.
- The first 2021 run was cut off at 17:06 UTC on 2026-12-18 during index
  build (the machine stopped; it had written no ranking or result) and was
  run to completion once at 01:17 UTC on 2026-12-19 with the same binary.

## Directory store: a content and its number are two files (2026-12-26)

The manifest commit is a compare-and-swap: write only if the manifest still
has the number it was read with. The directory store (`internal/store/dir.go`,
local runs and tests) keeps an object's content in `NAME` and its number in
`NAME.gen`.

- **Bug.** Two concurrent `Incremental` runs could both publish the same
  generation, the second over the first. Seen once, as a failure of
  `TestIncrementalLostRace`.
- **Cause.** `Read`, `Attrs` and `ReaderAt` read the content, then the number,
  and did not notice a write in between. A run could so hold the old manifest
  with the new number, and its commit passed. The commit protocol was right;
  the number it was given was not.
- **Fix.** A read takes the number, the content, then checks that the object
  has no lock file and that the number is the same; if not, it tries again
  (`Dir.settled`). After 2 s it fails with `store.ErrIncomplete`. A writer that
  never pauses can cause that too: 1 of 8 ten-second runs against about 40,000
  writes a second did. No run returned an unmatched pair. The manifest is
  written once per ingest run.
- **Crash.** Writers replace the content, then the number, then remove
  `NAME.lock`. A writer that dies, or fails to write the number, in between
  leaves the lock, so reads and writes of that object fail with an error and do
  not return the unmatched pair. A lock left at any other moment does the same,
  as a reader cannot tell the two apart. A loss of power, which can undo a
  rename, is not covered.
- **Repair.** With no writer running, raise the number in `NAME.gen` by one (no
  file counts as 1), then delete `NAME.lock`. Raising it is always safe: at
  worst a run that read the old number loses its commit.
- **Cloud Storage is not affected.** It returns the content and its number in
  one response, and the client resumes a broken download at that number.
  Production uses only Cloud Storage.
- **Tests.** `TestIncrementalLostRaceForced`, `TestDirReadsWriterBetween`,
  `TestDirReadsDuringWrite`, `TestDirCrashMidWrite`, `TestDirLeftoverLock`,
  `TestDirNumberWriteFails`.

## Failure tests F4-F7 (2026-12-28)

`scripts/fail/F*.sh` (`make fail-all`); logs in `results/raw/fail/`.

- **A corrupt current generation at cold start** was found to leave the server
  not ready. It now serves the newest previous generation the manifest names
  that loads, reports degraded, and switches when a newer one loads.
  `/v1/meta` then has no `code_version`, which the manifest records for the
  current generation only.
- **F6 on Cloud Run is FAIL.** After 200 bulk requests cancelled by the client,
  the goroutine count did not return to its baseline (+/-2) within 1 s, in two
  runs: it took 5.4 s in the first; in the second it was 22 against 17 at
  5.3 s, the last reading. The server logged no request as cancelled. It
  answered 93 with 200 and 35 with 503 in the first run, 84 and 62 in the
  second; the 503s are the server's own 2 s request deadline. In the second run
  Cloud Run started another instance during the flood, so not every reading is
  from one instance. Run locally, the same tool passes (0.4 s, 195 logged as
  cancelled). The likely cause, not confirmed, is that Cloud Run, which by
  default speaks HTTP/1 to the container, does not pass the client's cancel on
  to it.

- **F7: one failed request in each of two runs**, the one in flight on the
  process that was ended. Recovery was 0.65 s in the first run, where a second
  instance left over from F6 took over, and 4.2 s in the second, with one
  instance serving: the replacement started, loaded the generation in 2.1 s and
  was sent traffic when its startup probe next passed. Requests waited up to
  4.0 s in the second run (two waited 8.1 s), and k6 dropped 166 iterations it
  could not start.

### Future work (not built)

**End-to-end HTTP/2** to the container (h2c and Cloud Run's HTTP/2 setting),
then F6 again, to see whether a client's cancel then reaches the handler.
