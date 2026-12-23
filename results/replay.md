# Replay agreement (R38)

local · 13th Gen Intel(R) Core(TM) i5-13450HX · GOMAXPROCS=16 · go1.27.5 · route-views2 [2026-11-07T00:00:00Z, 2026-12-05T00:00:00Z) · 17 peers · wall 56m40s
`go run ./cmd/rrtool replay -window pinned`; raw numbers, every dump included: `results/raw/replay/2026-12-23-local.json`.

**Overall agreement: 99.959860%** (6163958012 equal of 6166433199 compared (peer, prefix) pairs, 336 dumps). Target >= 99.9%: **PASS**.
**At every dump (R38 as written): FAIL** (3 of 336 dumps below the target).

| per dump | agreement | dump time |
| --- | --- | --- |
| min | 94.157439% | 2026-11-10T00:00:00Z |
| median | 99.999978% | |
| max | 100.000000% | 2026-11-07T22:00:00Z |

| category | pairs | share | only in replay | only in dump | different origin |
| --- | --- | --- | --- | --- | --- |
| session reset | 0 | 0.0% | 0 | 0 | 0 |
| add-path | 0 | 0.0% | 0 | 0 | 0 |
| coverage gap | 181 | 0.0% | 177 | 4 | 0 |
| unexplained | 2475006 | 100.0% | 2468522 | 6424 | 60 |
| all disagreements | 2475187 | 100.0% | 2468699 | 6428 | 60 |

## Per peer

| peer | ASN | agreement | worst dump | dumps below target | session reset | add-path | coverage gap | unexplained |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 198.129.33.85 | 293 | 99.999974% | 99.997914% | 0 | 0 | 0 | 0 | 94 |
| 198.58.198.252 | 1403 | 99.999257% | 99.880780% | 2 | 0 | 0 | 13 | 2702 |
| 137.164.16.84 | 2152 | 99.999955% | 99.999067% | 0 | 0 | 0 | 0 | 162 |
| 202.232.0.3 | 2497 | 99.999981% | 99.998426% | 0 | 0 | 0 | 0 | 67 |
| 129.250.1.71 | 2914 | 99.999936% | 99.996465% | 0 | 0 | 0 | 36 | 194 |
| 147.28.0.3 | 3130 | 99.999946% | 99.998424% | 0 | 0 | 0 | 0 | 194 |
| 217.192.89.50 | 3303 | 99.999276% | 99.781838% | 1 | 0 | 0 | 0 | 2674 |
| 208.51.134.255 | 3549 | 99.999931% | 99.991519% | 0 | 0 | 0 | 40 | 206 |
| 168.209.255.146 | 3741 | 99.361140% | 0.000000% | 2 | 0 | 0 | 6 | 2155734 |
| 64.71.137.241 | 6939 | 99.913944% | 0.000000% | 1 | 0 | 0 | 1 | 311013 |
| 12.0.1.63 | 7018 | 99.999925% | 99.994628% | 0 | 0 | 0 | 31 | 236 |
| 140.192.8.16 | 20130 | 99.999924% | 99.989145% | 0 | 0 | 0 | 0 | 282 |
| 45.61.0.85 | 22652 | 99.999890% | 99.989848% | 0 | 0 | 0 | 1 | 395 |
| 105.16.0.247 | 37100 | 99.999753% | 99.943992% | 0 | 0 | 0 | 6 | 887 |
| 185.209.108.3 | 42013 | 99.999977% | 99.995769% | 0 | 0 | 0 | 47 | 39 |
| 91.218.184.60 | 49788 | 99.999984% | 99.999349% | 0 | 0 | 0 | 0 | 56 |
| 37.139.139.17 | 57866 | 99.999980% | 99.999441% | 0 | 0 | 0 | 0 | 71 |

## Lowest dumps

| dump | agreement | only in replay | only in dump | different origin |
| --- | --- | --- | --- | --- |
| rib.20261110.0000.bz2 | 94.157439% | 1076682 | 1 | 0 |
| rib.20261120.0000.bz2 | 94.157736% | 1078353 | 2 | 0 |
| rib.20261119.0800.bz2 | 98.240411% | 310775 | 0 | 0 |
| rib.20261113.1200.bz2 | 99.986960% | 10 | 2397 | 0 |
| rib.20261203.0600.bz2 | 99.992513% | 4 | 1298 | 0 |
| rib.20261203.0200.bz2 | 99.993505% | 1 | 1197 | 0 |
| rib.20261108.0000.bz2 | 99.996699% | 608 | 0 | 0 |
| rib.20261112.0200.bz2 | 99.998617% | 250 | 5 | 0 |
| rib.20261112.0000.bz2 | 99.998850% | 212 | 0 | 0 |
| rib.20261107.1000.bz2 | 99.999017% | 177 | 4 | 0 |

## How it is measured

- The reducer is initialised from the first dump of the window. At each later 2-hourly dump, the one stamped at the window's end included, the updates stamped before the dump's time are applied, the state is compared with the dump, and the state is then replaced by the dump. So each figure is the drift of at most the two hours since the previous dump, not of the whole window.
- A pair is a (listed peer, prefix) with a route in the replayed state, in the dump, or in both. Equal means the same origin AS; the rest of the AS path is not compared. Agreement = equal / all pairs. Most pairs do not change in two hours, so the figure says how much of the table is right, not what share of the changes was caught.
- Each disagreeing pair is put into the first category that applies: session reset (that peer had a state change in the 15 minutes before the dump), add-path (the dump holds more than one path for that peer and prefix), coverage gap (a gap overlaps the 15 minutes before the dump), unexplained. A category says what happened near the pair, not a proven cause.
- Input: 2688 update files, 665554966 listed peers' updates, 0 session resets (leaving Established); 0 files missing, 7 file errors, 0 dumps skipped, 7 coverage gaps.
  - updates.20261107.0945.bz2: 2 records failed to decode
  - updates.20261118.0115.bz2: 5 records failed to decode
  - updates.20261118.0215.bz2: 4 records failed to decode
  - updates.20261123.0715.bz2: 2 records failed to decode
  - updates.20261124.0930.bz2: 1 records failed to decode
  - updates.20261201.1315.bz2: 1 records failed to decode
  - updates.20261201.1500.bz2: 1 records failed to decode
  - 2026-11-07T09:45:00Z to 2026-11-07T10:00:00Z
  - 2026-11-18T01:15:00Z to 2026-11-18T01:30:00Z
  - 2026-11-18T02:15:00Z to 2026-11-18T02:30:00Z
  - 2026-11-23T07:15:00Z to 2026-11-23T07:30:00Z
  - 2026-11-24T09:30:00Z to 2026-11-24T09:45:00Z
  - 2026-12-01T13:15:00Z to 2026-12-01T13:30:00Z
  - 2026-12-01T15:00:00Z to 2026-12-01T15:15:00Z

## Investigation (2026-12-23): the three dumps below the target

The figures, categories and verdicts above are unchanged: **every dump >= 99.9% is FAIL**.
Raw outputs: `results/raw/replay/2026-12-23-investigation-local.txt`, from
`scripts/replay-investigate.py`, a read-only MRT reader that shares no code with our parser. Its
count of stale routes matches the replay's "only in replay" for the 11-20 dump (1,078,353) and is
within 15 and 7 pairs for the other two, which count every peer.

### Confirmed

**The peer is in the dump's peer table with zero routes** (not missing, not partial). All other
listed peers have a full table.

| failing dump | peer | routes, previous dump | routes, failing dump | next dump | first dump with routes again |
| --- | --- | --- | --- | --- | --- |
| 11-10 00:00 | AS3741 | 1,076,717 | 0 | 0 | 11-12 00:00 (0 at 11-11 22:00) |
| 11-19 08:00 | AS6939 | 1,100,890 | 0 | 0 | 11-20 00:00 (0 at 11-19 22:00) |
| 11-20 00:00 | AS3741 | 1,078,581 | 0 | 1,078,265 | 11-20 02:00 |

**The peer went silent in the update files while other peers kept sending, then re-sent its whole table**, ending with an End-of-RIB marker (RFC 4724).

| peer | last UPDATE | next UPDATE | silent | withdrawals in its last 60 s | prefixes re-announced | End-of-RIB |
| --- | --- | --- | --- | --- | --- | --- |
| AS3741 | 11-09 22:10:46 | 11-11 23:29:58 | 49 h 19 min | 87 | 1,077,613 by 23:45 | 11-11 23:33:39 |
| AS6939 | 11-19 07:12:13 | 11-19 22:12:56 | 15 h 1 min | 739,401 | 1,101,483 in 5 min | 11-19 22:13:40 |
| AS3741 | 11-19 22:38:00 | 11-19 23:06:52 | 29 min | 76 | 1,078,558 in 5 min | 11-19 23:10:14 |
| AS3741 | 11-19 23:37:32 | 11-20 00:08:51 | 31 min | 132 | 1,078,685 in 15 min | 11-20 00:11:26 |

**RouteViews' update files here hold no state-change records, and our parser is not skipping them.**
All 12,119,808 records in 119 sampled update files (20 peers) are BGP4MP_ET / MESSAGE_AS4
UPDATEs: no state change, OPEN, KEEPALIVE or NOTIFICATION. The 156 files read around the outages
hold no state change either. The same counter finds the record in a test file made with one, and
`internal/mrt` decodes state changes (`TestStateChange`). CAIDA's BGPStream paper says the same:
"Route Views does not dump state messages in their Updates dumps, hence it is possible for the
plugin to maintain a stale routing table for a VP that is actually down" (Orsini, King, Dainotti,
[BGPStream](https://www-old.caida.org/publications/papers/2015/bgpstream-tr/bgpstream-tr.pdf), 2015, footnote 6).

So the "session reset" category cannot fire on this data: its 0 does not mean no session dropped,
and the reducer's withdraw-on-session-down (R9) never runs on it. Only the resync at the next
table dump removes a dropped peer's routes.

### Effect on lookups

Between the peer's last UPDATE and the next table dump, the index holds routes the collector no
longer had. Both full and incremental ingest resync at every 2-hourly dump, so this lasts at most
about two hours (longer if a dump cannot be used): **1 h 49 min**, **48 min** and **22 min** in
the three cases. It is part of the recorded history: a later ingest run does not revise it.

A lookup is a union of origins over peers, so most stale routes change no answer. Judged against
the other listed peers' routes at the failing dump's time:

| stale routes, by effect on a lookup | 11-10 00:00 | 11-19 08:00 | 11-20 00:00 |
| --- | --- | --- | --- |
| origin unaffected: another peer has the same prefix and origin | 1,074,802 | 310,717 | 1,076,646 |
| right origin, too specific a prefix: only this peer had it, the covering prefix agrees | 1,739 | 23 | 1,632 |
| **wrong**: an extra origin that no other peer has for the prefix | 62 | 27 | 26 |
| **wrong**: only this peer had the prefix, the covering prefix has another origin | 47 | 0 | 26 |
| **wrong**: only this peer had the prefix, nothing covers it (should be a miss) | 17 | 1 | 23 |
| total stale | 1,076,667 | 310,768 | 1,078,353 |
| **prefixes that could answer with a wrong origin** | **126** | **28** | **75** |

`peers_seen` can be one too high, and not only during those hours. It is a count taken when the
prefix's origin set last changed. Removing a stale route that leaves the set as it was records no
event, so the old count stays until the set next changes; a set that changes while the route is
stale is counted with the dropped peer in it.

A drop that starts and ends between two dumps (AS3741, 11-19 22:38 to 23:07) is never removed: the
index keeps those routes throughout, and the agreement figure cannot see it.

### Likely, not proven

- Each silence is a BGP session drop between the peer and the collector. Zero routes, silence and a
  full re-announcement with End-of-RIB all point to it, but no record states it, and the cause is
  unknown.
- AS6939 withdrew much of its table just before it went silent, which suggests it was losing
  routes before the session ended.
- The collector dumps updates only (FRR's
  [`dump bgp updates`](https://docs.frrouting.org/en/latest/bgp.html) writes "only BGP updates
  messages", `dump bgp all` writes events too). We have not seen route-views2's configuration.

### Not looked at

- The other 9,374 disagreements, spread over the other 333 dumps.
- How many drops in the window start and end between two dumps.

RouteViews data is licensed CC BY 4.0 (University of Oregon RouteViews).
