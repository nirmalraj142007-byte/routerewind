# Ranking v2 design log (Phase 17B, Stage A): local

Every ranking design tried on the training incidents, in order, with its
results, the failures included. Measured locally (WSL2, route-views2 files in
`data/raw`, verified against `data/lock.json`). Nothing here is committed or
approved; v1 (DDR-13, `internal/detect/ranking.go`) is unchanged.

Training set (committed alone in 723b40e, before any of this data was
fetched): 2018-route53 (AS10297), 2008-youtube (AS17557), 2020-rostelecom
(AS12389). Pass rule (committed): best hijack row at rank <= 10 with the
60 s window. Held-out incidents (2017-dvlink, 2021-vodafone) were not
fetched or opened.

Every v2 iteration is computed from the same replay; `rrtool rank2` reports
all of them side by side, so the numbers below for older iterations were
re-measured with the final code (they match the first measurement of each).

## Results

Best hijack-row rank, windows 30 / 60 / 120 s. **Bold** = passes (60 s <= 10).

| Iteration | 2018-route53 | 2008-youtube | 2020-rostelecom |
| --- | --- | --- | --- |
| v1 (DDR-13, PeersSeen) | 2,585 of 2,866 | 2,976 of 6,562 | 3,659 of 15,658 |
| v2.0: Novel, Spread, Addresses | 69 / 69 / 69 | 26 / 27 / 30 | 52 / **3** / 3 |
| v2.1: Unrelated (child's routes), Novel, Spread | 41 / 41 / 41 | 7 / **6** / 6 | 17 / 16 / 16 |
| v2.2: Unrelated (any route), Novel, Spread | 25 / 25 / 25 | 5 / **5** / 5 | 12 / 13 / 13 |
| v2.2 after the AS path fix | 25 / 25 / 25 | 4 / **4** / 4 | 12 / 13 / 13 |
| v2.3: + CAIDA relations, + 3-day Novel lookback | **7 / 7 / 7** | **1 / 1 / 1** | **3 / 2 / 2** |

The v2.3 row is the committed row rule; DDR-14's scoring (below, "v2.3")
gives 7 / 1 / 2 at 60 s too.

**No iteration passes all three.** v2.2 (the current draft) passes 2008 and
fails 2018 (rank 25) and 2020 (rank 13).

Supporting counts (conflicts that began inside the window):

| | 2018 | 2008 | 2020 |
| --- | --- | --- | --- |
| conflicts (all / began in window) | 98,893 / 2,866 | 181,525 / 6,562 | 518,433 / 15,658 |
| novel | 101 | 90 | 5,948 |
| unrelated at 60 s, v2.1 / v2.2 | 1,472 / 673 | 2,375 / 1,505 | 9,495 / 6,937 |
| unrelated and novel at 60 s (v2.2) | 34 | 16 | 5,363 |
| selected peers that carried the hijack origin | 6 of 32 | 32 of 32 | 32 of 32 |
| hijack rows | 5 | 2 | 6,858 |

## Replay check (all iterations)

Spread is computed by replaying the selected peers' first table dump and
updates (ingest's R11 alignment). Check: every conflict that starts with a
change of the child's own set has at least one peer carrying a new origin at
the end of its Start second. Violations: 2018 0 of 2,503; 2008 0 of 3,119;
2020 0 of 14,284. For 2018 the replay gives the hijack 6 peers within 60 s,
matching the independent Day-2 scan (1 peer at the first second, 6 within
38 s).

## v2.0: Novel, Spread(W), Addresses

Designed from the research summary before any training data was opened:

1. Novel: a new origin never seen under the covering prefix's subtree
   before Start (PHAS, Lad et al. 2006: alarm when an origin joins the
   prefix's origin set).
2. Spread(W): selected peers carrying a new origin within W of Start;
   W = 60 s = 2 eBGP MRAI intervals (RFC 4271 §9.2.1.1, §10). Visibility as
   ARTEMIS (Sermpezis et al. 2018) and Testart et al. (IMC 2019) measure
   it.
3. Addresses descending (Argus: some hijacks pollute most of the Internet;
   size as a priority).

Result: fails 2018 (69) and 2008 (27); passes 2020 at 60 s (3) but not at
30 s (52). What sat above the hijacks: novel, fully visible
(31-32 of 32 peers) more-specifics. Many were customer routes under a
provider's aggregate: DoD /16s under AS721, AS19816 under Cogent AS174,
AS22923 /23s under AS21769, Telkom AS7713 under AS17974; in 2008 also many
children of 0.0.0.0/0 (announced by AS12956) and AS26750 /24s under AT&T,
Verizon and Cogent. In 2008, Addresses put spread-32 conflicts with more
addresses ahead of the hijacked /24.

## v2.1: Unrelated (child's own routes), Novel, Spread(W)

Change: a first key, Unrelated. No route to the child that carried a new
origin within W had an AS path through an ancestor origin. Source:
Cloudflare's detector (Zhang & Martinho, 2023): "if the new AS path still
goes through the old origin, it's probably not a hijack". The rule was
noted during the research step. It was added after seeing v2.0's
results, because customer more-specifics were the largest benign class
above the hijack **in all three** training incidents, not only in 2018.
Addresses was dropped to keep at most three signals.

Result: 2008 passes (6). 2018 improves to 41 but fails. 2020 gets worse:
16, down from 3, because the hijack's /24s now tie at 32 of 32 peers with
many earlier conflicts, and ties go by Start. Above 2018's hijack: 40
unrelated, novel conflicts seen by more peers. These include
sibling and provider pairs that the child's own paths do not reveal:
Telkom AS7713 under AS17974, with private ASNs in the set; AS22923 under
AS21769/27229/2901; AS4780 under AS131149.

## v2.2: Unrelated (any route of either origin), Novel, Spread(W)

Change: Unrelated is widened. A conflict is related at W if, by Start+W,
some selected peer had any IPv4 route originated by a new origin with an
ancestor origin on its path, or the other way round. Either network then
carries the other's routes: transit, a customer or a sibling. Source:
Cloudflare (2023) counts AS relationships and siblings as evidence
against a hijack. Cho et al. (TMA 2019) drop events between sibling ASes
as likely traffic engineering. The relationship is read from the
collector's own paths, so no outside dataset (CAIDA AS-rel, AS2org) is
needed. Still three signals and no constants.

Result: 2008 passes (5). The children of 0.0.0.0/0 left its top; they are
now related through AS12956. 2018 improves to 25 but fails. 2020 improves
to 13 but fails. The new rule also demoted the Rostelecom rows over Akamai
AS20940 prefixes, because AS20940 and AS12389 appear on each other's paths
(transit or caches), so the best hijack rows are now over AS16625 and
AS16509 prefixes.

**Stopped here.** I said before running v2.2 that it would be the last
iteration without your review. Another change made after seeing the
training ranks would be tuning to the training set.

## Why v2.2 fails: two structural findings

1. **2018 is a low-visibility hijack.** It reached 6 of 32 peers. With
   Spread descending as the last key, it can only rank above unrelated,
   novel conflicts seen by fewer peers. In 2018 there are 24 such conflicts
   seen by 25-32 peers (AS22923 x9, AS201343, AS48976, AS20546, AS134848,
   AS387 x3, and others). With these signals, a rank of 10 would need
   a key that puts a 6-peer conflict above them. The only BGP-derived
   candidates seen so far are duration (the hijack lasted 6,961 s, many of
   the rows above it lasted past the window's end) and group size. Both
   would be chosen after looking at 2018, and duration is not known when
   an alert is raised.
2. **2020 is decided by the tie-break.** At 60 s, 454 unrelated, novel
   conflicts tie at 32 of 32 peers. The hijack (19:27:06) ranks 13 because
   12 tied conflicts began earlier in the window. With one ranked row per
   conflict, a mass event's thousands of rows (6,858 here) do not help it.

## Ordinary days (v2.2, 60 s)

Three 24 h days from the pinned window, `data/peers.json` (17 peers), no
incident. Files: `v2-day-<date>-local.json` (top 20 each).

| Day | began in window | novel | unrelated (60 s) | unrelated and novel | of those, seen by >= 15 / >= 16 of 17 | replay check |
| --- | --- | --- | --- | --- | --- | --- |
| 2026-11-10 | 13,171 | 919 | 1,852 | 119 | 76 / 69 | 17 of 12,415 had no peer at start |
| 2026-11-19 | 5,026 | 362 | 2,364 | 168 | 82 / 61 | 0 of 4,456 |
| 2026-12-02 | 4,637 | 318 | 2,246 | 181 | 87 / 69 | 0 of 4,151 |

**What dominates the top 20 on every day: unrelated, novel more-specifics
seen by 16 or 17 of the 17 peers, in order of start time.** On each day
there are 61-69 conflicts that are unrelated, novel and seen by at least 16
peers, so the top 20 is decided by the Start tie-break: the top 20 ends at
13:50 (11-10), 10:19 (11-19) and 04:51 (12-02). Most are long-lived (13 to
16 of each top 20 lasted over an hour, many to the end of the day): a new
origin announcing a /22-/24 under someone else's /12-/23 and keeping it.
Some new origins recur, announcing under several unrelated aggregates and
on more than one day (AS218780 on all three days, under AS7029, AS46450,
AS6079 and AS11404; AS26337 under AS31898 on 11-19 and 12-02; AS210277
under three aggregates on 12-02). They are
consistent with address leasing or reassignment, but could also be
low-profile hijacks. Ordinary days have no ground truth, so I can't say
which. A few are bursts of seconds (5-59 s), the rest are hours.

Replay check: on 2026-11-10, 17 conflicts (0.14%) had no replayed peer
carrying the new origin at their first second. It was 0 in every other run.
The replay applies only the window's first table dump; ingest resyncs with
every later dump (2-hourly), so over 24 h the two can drift. This bounds
how exact Spread is on long windows; the training windows (8 h) show no
drift.

What this means for v2: on an ordinary day, a fully visible, novel origin
that no path links to the covering prefix's origin is common, about 60-70
a day. With Spread as the last key, a hijack ranks in the top 10 only if it
is fully visible and starts before most of them. A partially visible one
(2018) cannot.

## Not done (would be design changes; your call)

- Using outside data that Cloudflare relies on: RPKI ROAs and IRR route
  objects for the hijack time, CAIDA AS relationships and AS2org. These
  are new data sources.
- Ranking alert groups (new origin x victim origin, by start) rather than
  single conflicts. This is how the incident reports describe events
  ("AS12389 announced N prefixes of M networks").
- A default-route rule (0.0.0.0/0 as the ancestor). v2.2's link rule already
  removes those rows from the 2008 top without one.

## Deviations and data notes

- **2008 window**: the committed rule gives 2008-02-24 16:00 to 2008-02-25
  00:00. Archives of that era name files by their real dump time
  (RIBs 16:20, 18:22, 20:24, ...; updates off the 15-minute marks), so the
  window was run from the first dump, 16:20, for 8 h (to 00:20)
  (`-from/-to`, recorded in the lock as window `v2-2008-youtube`). Peers:
  `data/peers-2008-youtube.json`, 32 of 40 full-feed (Day-2 fallback rule).
- **Tooling changes needed to read 2008** (uncommitted, separate from v2):
  `fetch -listing` (plan from directory listings), a TABLE_DUMP v1 decoder
  in `internal/mrt` (2008 RIBs are type 12), `rrtool day2` finding files
  stamped inside a slot, and opt-in AS-path callbacks
  (`ReadRIBPaths`/`ReadUpdatesPaths`) for the replay.
- **Pre-existing ASN misparse** (not caused by v2, fixed before v2.3; see
  "AS path fix and v2.2 rerun" below): some 2008 2-byte AS paths decoded as
  4-byte ASNs in gobgp's autodetect (e.g. origin 125375606, 343304632;
  469281654 = 7160<<16 | 43894). 2008's top row (198.26.144.0/20) carried
  such ASNs.
- Later RIB dumps inside a window are not re-applied by the replay (ingest
  resyncs with them). The replay check above bounds the effect at Start.

## Decision after v2.2 (2026-12-18, project owner)

One final, principled iteration (v2.3), then design stops.

- **Persistence is dropped.** A "still announced after D minutes" signal
  uses information from after the alert (it can only be known D minutes
  later), and on an 8 h window it favours conflicts that start early (a
  conflict that starts in the last D minutes can never be persistent).
  Neither is acceptable for a ranking, so it was not tried.
- v2.3 strengthens Unrelated with outside data (CAIDA), keeps 3 signals and
  no fitted constants; DDR-14 fixes the scoring, the victim space, the
  Novel lookback and the bars before any held-out run (`docs/design.md`).

## AS path fix and v2.2 rerun (2026-12-18)

gobgp decodes an AS_PATH as 4-byte when its bytes are valid as 4-byte, so
a 2-byte path whose bytes also parse as 4-byte came out wrong (2008:
SEQ{7160 43894} SEQ{36561} read as SEQ{469281654, 33656529}). Fix in
`internal/mrt`: records that are 2-byte by their MRT type (BGP4MP MESSAGE
and MESSAGE_ADDPATH, TABLE_DUMP v1; RFC 6396) are re-decoded as 2-byte;
AS4 records are untouched. Test `TestTwoBytePathMisparse` (fails without
the fix). The sample-day segment is byte-identical after the fix (sha256
67c3b45c…258e, 41,613,944 bytes, stamp zeroed); all mrt tests and fuzz
targets pass.

v2.2 rerun on fresh indexes (datasets `v23-<id>`; files
`v2-<id>-v22-asfix-local.json`; the earlier runs are kept as
`…-v22-pre-asfix-local.json`). Best hijack-row rank (committed row rule),
30 / 60 / 120 s:

| | before fix | after fix |
| --- | --- | --- |
| 2018 v2.2 | 25 / 25 / 25 | 25 / 25 / 25 |
| 2008 v2.2 | 5 / 5 / 5 | **4 / 4 / 4** |
| 2020 v2.2 | 12 / 13 / 13 | 12 / 13 / 13 |
| 2018 v2.1 / v2.0 | 41 / 69 (60 s) | 41 / 67 |
| 2008 v2.1 / v2.0 | 6 / 27 | 5 / 25 |
| 2020 v2.1 / v2.0 | 16 / 3 | 16 / 3 |
| 2018 / 2008 / 2020 v1 (DDR-13) | 2,585 / 2,976 / 3,659 | 2,580 / 2,946 / 3,656 |
| conflicts began in window | 2,866 / 6,562 / 15,658 | 2,861 / 6,515 / 15,655 |

The fix removed 5 (2018), 47 (2008) and 3 (2020) conflicts that the
misparse had created. 2008's former top row (198.26.144.0/20, new origins
125375606, 343304632, 4294967294) is gone. **The committed 2018 blind-run
result (DDR-13 rank 2,585 of 2,866, `results/detector.md`) becomes 2,580 of
2,861 with the fixed parser**; route-views2 still had some 2-byte sessions
in 2018. The committed file is not changed here.

## v2.3: CAIDA relations and a 3-day Novel lookback (final iteration)

Definition (DDR-14 in `docs/design.md`): Unrelated = not (the v2.2 path
rule, or a CAIDA serial-1 provider-customer link either way, or the same
CAIDA as2org organisation); Novel looks back 3 days before the window as
well; Spread unchanged. Still 3 signals, no fitted constants. Everything
in DDR-14 (scoring, victim space, N = 3, snapshot rule, bars) was fixed
before the first v2.3 run.

**How N = 3 was chosen.** From data availability only: 3 days is the most
history the pinned window (from 2026-11-07) gives the first ordinary day,
2026-11-10, without fetching outside it, and the same N is used for every
window. It was fixed before any lookback result: the 3-day history fetches
started 2026-12-18 13:00 UTC, the lookback code was written from 13:11, and
the first run with a lookback (the ordinary-day warm-up) was at 13:20. No
other N was tried to choose it. Every value ever run, with the training
best ranks at 30 / 60 / 120 s under DDR-14:

| N (days) | when, why | 2018 | 2008 | 2020 |
| --- | --- | --- | --- | --- |
| 3 | the v2.3 runs (13:5x) | 7 / 7 / 7 | 1 / 1 / 1 | 59 / 2 / 2 |
| 0 | after the v2.3 results, only to split lookback from CAIDA | 23 / 23 / 23 | 4 / 4 / 4 | 65 / 7 / 7 |

(N = 0 with the v2.2 keys is v2.2 itself: 25 / 4 / 13 at 60 s.)

Snapshots used (archive timestamp before the window): 2018 as-rel
20180401 (122,026 p2c links), as2org 20180101 (83,749 ASes); 2020 as-rel
20200101 (132,565), as2org 20200101 (94,120); 2008 none; ordinary days
20261101 for both. Lookback inputs: the table dump at or before (start - 3
days) plus 288 (2008: 284) update files, all in the lock (windows
`v2-hist-*`). 121 records of the 2008 lookback files failed to decode
(none in 2018 or 2020); they are skipped.

**DDR-14 scoring, split by change** (best rank at 30 / 60 / 120 s; runs
`…-v23-nolookback-local.json` without the lookback, `…-v23-local.json`
with it; each file ranks v2.2 and v2.3 on the same replay):

| | 2018 | 2008 | 2020 |
| --- | --- | --- | --- |
| v1 (DDR-13) | 2,580 | 2,946 | 3,755 |
| v2.2 | 25 / 25 / 25 | 4 / 4 / 4 | 72 / 13 / 13 |
| v2.2 + CAIDA | 23 / 23 / 23 | 4 / 4 / 4 (no CAIDA source) | 65 / 7 / 7 |
| v2.2 + lookback | 7 / 7 / 7 | 1 / 1 / 1 | 65 / 7 / 7 |
| v2.3 (both) | **7 / 7 / 7** | **1 / 1 / 1** | 59 / **2** / 2 |

Medians and top-50 counts are in DDR-14. Supporting counts (in window,
60 s):

| | 2018 | 2008 | 2020 |
| --- | --- | --- | --- |
| novel, without / with lookback | 99 / 35 | 88 / 25 | 5,947 / 5,855 |
| related by CAIDA | 1,443 | 0 | 2,697 |
| unrelated, v2.2 / v2.3 | 673 / 332 | 1,503 / 1,503 | 6,937 / 6,703 |
| unrelated and novel, v2.3 | 14 | 8 | 5,346 |

Reading: the lookback removes conflicts whose "new" origin had been seen
under the same aggregate in the 3 days before; in 2018 and 2008 those
were what outranked the hijack. CAIDA relates 1,443 (2018) and 2,697
(2020) conflicts; it moves 2020 (13 to 7, or 7 to 2 with the lookback) and
barely moves 2018 (25 to 23). Which CAIDA source (provider-customer or
organisation) related each conflict was not recorded. 2018 stops at 7: six unrelated, novel conflicts seen by
25-32 peers rank above a hijack only 6 of 32 peers carried. 2020 at 30 s
is 59.

**Ordinary days, v2.3 at 60 s** (17 peers):

| day | novel (no lookback / lookback) | related by CAIDA | unrelated v2.2 / v2.3 | unrelated and novel | of those, seen by >= 16 | replay check |
| --- | --- | --- | --- | --- | --- | --- |
| 2026-11-10 | 919 / 841 | 12,084 | 1,852 / 612 | 83 | 64 | 17 of 12,415 |
| 2026-11-19 | 362 / 228 | 4,147 | 2,364 / 448 | 77 | 51 | 0 of 4,456 |
| 2026-12-02 | 318 / 251 | 3,263 | 2,246 / 841 | 141 | 58 | 0 of 4,151 |

With the lookback alone (no CAIDA; runs kept outside the repo) the "seen
by >= 16" counts were 65 / 54 / 60, so CAIDA removes only 1-3 of them a
day: most fully visible, novel conflicts have no CAIDA link to the
covering origin. The top
20 is still ordered by start time (it ends at 16:07, 11:17 and 06:41).
Recurring new origins in the top 30: AS11404 (9 rows, 11-10), AS967 with
AS1054 (11-19), AS210277 (8 rows, 12-02), AS218780 (11-10 and 11-19).

**Stop.** Design stops here, as decided. v2.3 meets the primary bar on
all three training incidents at 60 s, but it was shaped by them; the
held-out pair (Stage B) is the test, and on ordinary days a hijack that
only a few peers carry would rank below 50-65 fully visible, unrelated,
novel conflicts a day.

**Operational note.** Two queued runs waited on `pgrep -f`, which matched
their own shell's command line, so they never started; I stopped them and
ran everything from one sequential script. No result was affected (each
run is one `rrtool rank2` process writing its own file).

## Stage B: held-out result (2026-12-18/19)

Run once per incident, v2.3 as registered (8174bbe), DDR-14 scoring; full
table and notes in DDR-14 (`docs/design.md`). Best rank at 60 s:
**2017-dvlink 25 (primary FAIL, secondary pass), 2021-vodafone 4 (pass,
pass)**: 1 of 2 against 3 of 3 in training. On 2017, v1 (DDR-13) does
better than v2.3 (best rank 1, 19 against 16 in the top 50). Results:
`v2-2017-dvlink-v23-local.json`, `v2-2021-vodafone-v23-local.json`. The
first 2021 run was interrupted mid-ingest before writing anything and was
run to completion once afterwards. Design stays stopped.

