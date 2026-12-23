# Replay agreement (R38)

local · 13th Gen Intel(R) Core(TM) i5-13450HX · GOMAXPROCS=16 · go1.27.5 · route-views2 [2026-11-07T00:00:00Z, 2026-12-05T00:00:00Z) · 17 peers · wall 56m40s
`go run ./cmd/rrtool replay -window pinned`; raw numbers, every dump included: `results/raw/replay/2026-12-23-local.json`.

**Overall agreement: 99.959860%** (6163958012 equal of 6166433199 compared (peer, prefix) pairs, 336 dumps). Target >= 99.9%: **PASS**.
**At every dump (R38 as written): FAIL** (3 of 336 dumps below the target).

Investigation of dumps below the target, written by hand: [replay-investigation.md](replay-investigation.md).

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

RouteViews data is licensed CC BY 4.0 (University of Oregon RouteViews).
