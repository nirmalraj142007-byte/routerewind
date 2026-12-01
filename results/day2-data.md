local · 13th Gen Intel(R) Core(TM) i5-13450HX · GOMAXPROCS=16

# Day-2 data report: route-views2, 2026-11-28 (UTC)

Generated 2026-11-29T16:04:43Z with `go run ./cmd/rrtool day2` (go1.27.4). Raw numbers: `results/raw/day2/day2-2026-11-28.json`. Data: RouteViews (University of Oregon), CC BY 4.0. MB and GB are 10^6 and 10^9 bytes. Times are collector receive time, whole seconds, UTC.

## 1. Volume

| | files present / expected | compressed | decompressed | ratio |
| --- | --- | --- | --- | --- |
| Updates | 96 / 96 | 0.109 GB | 0.991 GB | 9.1x |
| RIBs | 12 / 12 | 0.963 GB | 15.872 GB | 16.5x |

Files missing: none.

## 2. Decode rate

One goroutine, `mrt.Open` + `mrt.ReadUpdates` with no callbacks, over 4 update files (updates.20261128.0000.bz2, updates.20261128.0015.bz2, updates.20261128.0030.bz2, updates.20261128.0045.bz2), run before any other work.

| compressed MB/s | decompressed MB/s | records/s | records | seconds |
| --- | --- | --- | --- | --- |
| 2.9 | 30.1 | 195507 | 247828 | 1.27 |

bzip2 alone (decompress to io.Discard, same files): 0.92 s, 72% of the full decode time. **bzip2 dominates the decode cost.**

RIB decode, same conditions (one goroutine, `mrt.ReadRIB`, nothing else running) on rib.20261128.0000.bz2: 2.0 MB/s compressed, 33.7 MB/s decompressed, 18693016 entries in 39.3 s.

## 3. Per peer

Prefix counts from the day's first RIB (rib.20261128.0000.bz2). Update counts from all of the day's update files. An origin change is an announcement whose origin differs from that peer's previous origin for the prefix (seeded from the first RIB; a withdrawal does not reset it; a prefix the peer never had counts).

| peer | ASN | IPv4 | IPv6 | announcements | withdrawals | state changes | origin changes | full-feed | noisy | chosen |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 185.209.108.3 | 42013 | 1120431 | 0 | 308430 | 11044 | 0 | 2468 | yes |  | yes |
| 140.192.8.16 | 20130 | 1105427 | 0 | 1569365 | 38663 | 0 | 3833 | yes |  | yes |
| 198.129.33.85 | 293 | 1103278 | 0 | 378385 | 26627 | 0 | 2639 | yes |  | yes |
| 217.192.89.50 | 3303 | 1101591 | 0 | 258557 | 52564 | 0 | 3658 | yes |  | yes |
| 64.71.137.241 | 6939 | 1101393 | 0 | 790061 | 33385 | 0 | 3139 | yes |  | yes |
| 198.58.198.252 | 1403 | 1089466 | 0 | 774014 | 44884 | 0 | 2653 | yes |  | yes |
| 147.28.0.3 | 3130 | 1080999 | 0 | 1880376 | 24121 | 0 | 2581 | yes |  | yes |
| 202.232.0.3 | 2497 | 1080486 | 0 | 441917 | 24364 | 0 | 2654 | yes |  | yes |
| 168.209.255.146 | 3741 | 1078473 | 0 | 3120056 | 84080 | 0 | 3698 | yes |  | yes |
| 105.16.0.247 | 37100 | 1078433 | 0 | 1293301 | 34671 | 0 | 4539 | yes |  | yes |
| 91.218.184.60 | 49788 | 1077883 | 0 | 685860 | 31148 | 0 | 3395 | yes |  | yes |
| 45.61.0.85 | 22652 | 1076781 | 0 | 1116172 | 56456 | 0 | 3560 | yes |  | yes |
| 37.139.139.17 | 57866 | 1075829 | 0 | 731021 | 26059 | 0 | 2690 | yes |  | yes |
| 137.164.16.84 | 2152 | 1074728 | 0 | 674819 | 40879 | 0 | 2407 | yes |  | yes |
| 129.250.1.71 | 2914 | 1074502 | 0 | 1279852 | 61728 | 0 | 2663 | yes |  | yes |
| 208.51.134.255 | 3549 | 1074206 | 0 | 352572 | 50211 | 0 | 2558 | yes |  | yes |
| 12.0.1.63 | 7018 | 1072792 | 0 | 679915 | 79929 | 0 | 2845 | yes |  | yes |
| 162.251.163.2 | 53767 | 182904 | 0 | 31070 | 21105 | 0 | 1043 |  |  |  |
| 163.253.3.14 | 11537 | 23696 | 0 | 14121 | 4733 | 0 | 59 |  |  |  |
| 203.181.248.195 | 7660 | 19718 | 0 | 37030 | 27202 | 0 | 55 |  |  |  |

## 4. Noisy peers

Rule: a peer is noisy when its update count (announcements + withdrawals) is more than 5x the median of full-feed peers. Median of full-feed peers: 759844 updates, limit 3799220.

Noisy peers: none.

## 5. Peer selection

Rule (written before the numbers, applied as written):

1. Full-feed = IPv4 prefix count >= 90% of the maximum IPv4 count seen in the day's first RIB (max here: 1120431, threshold 1008388).
2. Drop noisy peers (section 4).
3. Take the 10 peers with the most IPv4 prefixes; ties go to the lower ASN.
4. Fallback: if the projected 28-day E for those 10 peers is below 5000000 (section 6), use instead all full-feed peers excluding noisy peers, capped at 32 (most IPv4 prefixes first, ties by lower ASN).

The fallback applies (top-10 projected E 892136 < 5000000). Selected (17):

- 105.16.0.247 AS37100
- 12.0.1.63 AS7018
- 129.250.1.71 AS2914
- 137.164.16.84 AS2152
- 140.192.8.16 AS20130
- 147.28.0.3 AS3130
- 168.209.255.146 AS3741
- 185.209.108.3 AS42013
- 198.129.33.85 AS293
- 198.58.198.252 AS1403
- 202.232.0.3 AS2497
- 208.51.134.255 AS3549
- 217.192.89.50 AS3303
- 37.139.139.17 AS57866
- 45.61.0.85 AS22652
- 64.71.137.241 AS6939
- 91.218.184.60 AS49788

IPv4 and IPv6 prefixes per selected peer in rib.20261128.0000.bz2: AS37100 1078433 / 0; AS7018 1072792 / 0; AS2914 1074502 / 0; AS2152 1074728 / 0; AS20130 1105427 / 0; AS3130 1080999 / 0; AS3741 1078473 / 0; AS42013 1120431 / 0; AS293 1103278 / 0; AS1403 1089466 / 0; AS2497 1080486 / 0; AS3549 1074206 / 0; AS3303 1101591 / 0; AS57866 1075829 / 0; AS22652 1076781 / 0; AS6939 1101393 / 0; AS49788 1077883 / 0 (IPv4 / IPv6). None of the selected peers has an IPv6 prefix in this RIB.

Written to `data/peers.json` (17 peers, sorted by ASN then address).

## 6. Projection

| peer set | origin changes per day | x 28 days |
| --- | --- | --- |
| top 10 by IPv4 prefixes (10) | 31862 | 892136 |
| selected (17) | 51980 | 1455440 |
| all full-feed (17) | 51980 | 1455440 |

The sum of per-peer origin changes is an upper bound for E: the index stores changes of the union of origins over peers, so changes seen by several peers count once there. The union-level E is measured in Phase 3.

Fallback rule: if the projected union E < 5000000 over 28 days, use all full-feed peers excluding noisy peers, capped at 32 (most IPv4 prefixes first, ties by lower ASN). Projected E for the top 10 is 892136 < 5000000, so **the fallback applies now**; the selected 17 peers project to 1455440. Phase 3 measures the union E for this set.

## 7. Incident visibility

Window 2018-04-24T08:00:00Z to 2018-04-24T16:00:00Z: 32 update files. Every announcement of a prefix inside 205.251.192.0/21 with origin AS10297, first and last time seen per peer and prefix. "chosen" marks a peer that is one of today's chosen peers (exact = same address and ASN; asn = same ASN, different address).

| prefix | peer | ASN | first seen | last seen | announcements | chosen |
| --- | --- | --- | --- | --- | --- | --- |
| 205.251.192.0/24 | 198.129.33.85 | 293 | 2018-04-24T11:06:19Z | 2018-04-24T12:58:30Z | 2 | exact |
| 205.251.192.0/24 | 64.71.137.241 | 6939 | 2018-04-24T11:05:41Z | 2018-04-24T11:05:41Z | 1 | exact |
| 205.251.192.0/24 | 96.4.0.55 | 11686 | 2018-04-24T11:06:06Z | 2018-04-24T11:06:06Z | 1 | - |
| 205.251.192.0/24 | 202.73.40.45 | 18106 | 2018-04-24T11:05:42Z | 2018-04-24T11:05:42Z | 1 | - |
| 205.251.192.0/24 | 203.189.128.233 | 23673 | 2018-04-24T11:06:07Z | 2018-04-24T11:06:07Z | 1 | - |
| 205.251.192.0/24 | 185.44.116.1 | 47872 | 2018-04-24T11:05:42Z | 2018-04-24T12:58:08Z | 4 | - |
| 205.251.192.0/24 | 140.192.8.16 | 54728 | 2018-04-24T11:05:42Z | 2018-04-24T11:05:42Z | 1 | - |
| 205.251.193.0/24 | 198.129.33.85 | 293 | 2018-04-24T11:06:19Z | 2018-04-24T12:58:30Z | 2 | exact |
| 205.251.193.0/24 | 64.71.137.241 | 6939 | 2018-04-24T11:05:41Z | 2018-04-24T11:05:41Z | 1 | exact |
| 205.251.193.0/24 | 96.4.0.55 | 11686 | 2018-04-24T11:06:06Z | 2018-04-24T11:06:06Z | 1 | - |
| 205.251.193.0/24 | 202.73.40.45 | 18106 | 2018-04-24T11:05:42Z | 2018-04-24T11:05:42Z | 1 | - |
| 205.251.193.0/24 | 203.189.128.233 | 23673 | 2018-04-24T11:06:07Z | 2018-04-24T11:06:07Z | 1 | - |
| 205.251.193.0/24 | 185.44.116.1 | 47872 | 2018-04-24T11:05:42Z | 2018-04-24T12:58:08Z | 4 | - |
| 205.251.193.0/24 | 140.192.8.16 | 54728 | 2018-04-24T11:05:42Z | 2018-04-24T11:05:42Z | 1 | - |
| 205.251.195.0/24 | 198.129.33.85 | 293 | 2018-04-24T11:06:19Z | 2018-04-24T12:58:30Z | 2 | exact |
| 205.251.195.0/24 | 64.71.137.241 | 6939 | 2018-04-24T11:05:41Z | 2018-04-24T11:05:41Z | 1 | exact |
| 205.251.195.0/24 | 96.4.0.55 | 11686 | 2018-04-24T11:06:06Z | 2018-04-24T11:06:06Z | 1 | - |
| 205.251.195.0/24 | 202.73.40.45 | 18106 | 2018-04-24T11:05:42Z | 2018-04-24T11:05:42Z | 1 | - |
| 205.251.195.0/24 | 203.189.128.233 | 23673 | 2018-04-24T11:06:07Z | 2018-04-24T11:06:07Z | 1 | - |
| 205.251.195.0/24 | 185.44.116.1 | 47872 | 2018-04-24T11:05:42Z | 2018-04-24T12:58:08Z | 4 | - |
| 205.251.195.0/24 | 140.192.8.16 | 54728 | 2018-04-24T11:05:42Z | 2018-04-24T11:05:42Z | 1 | - |
| 205.251.197.0/24 | 198.129.33.85 | 293 | 2018-04-24T11:06:19Z | 2018-04-24T12:58:30Z | 2 | exact |
| 205.251.197.0/24 | 64.71.137.241 | 6939 | 2018-04-24T11:05:41Z | 2018-04-24T11:05:41Z | 1 | exact |
| 205.251.197.0/24 | 96.4.0.55 | 11686 | 2018-04-24T11:06:06Z | 2018-04-24T11:06:06Z | 1 | - |
| 205.251.197.0/24 | 202.73.40.45 | 18106 | 2018-04-24T11:05:42Z | 2018-04-24T11:05:42Z | 1 | - |
| 205.251.197.0/24 | 203.189.128.233 | 23673 | 2018-04-24T11:06:07Z | 2018-04-24T11:06:07Z | 1 | - |
| 205.251.197.0/24 | 185.44.116.1 | 47872 | 2018-04-24T11:05:42Z | 2018-04-24T12:58:08Z | 4 | - |
| 205.251.197.0/24 | 140.192.8.16 | 54728 | 2018-04-24T11:05:42Z | 2018-04-24T11:05:42Z | 1 | - |
| 205.251.199.0/24 | 198.129.33.85 | 293 | 2018-04-24T11:06:19Z | 2018-04-24T12:58:30Z | 2 | exact |
| 205.251.199.0/24 | 64.71.137.241 | 6939 | 2018-04-24T11:05:41Z | 2018-04-24T11:05:41Z | 1 | exact |
| 205.251.199.0/24 | 96.4.0.55 | 11686 | 2018-04-24T11:06:06Z | 2018-04-24T11:06:06Z | 1 | - |
| 205.251.199.0/24 | 202.73.40.45 | 18106 | 2018-04-24T11:05:42Z | 2018-04-24T11:05:42Z | 1 | - |
| 205.251.199.0/24 | 203.189.128.233 | 23673 | 2018-04-24T11:06:07Z | 2018-04-24T11:06:07Z | 1 | - |
| 205.251.199.0/24 | 185.44.116.1 | 47872 | 2018-04-24T11:05:42Z | 2018-04-24T12:58:08Z | 4 | - |
| 205.251.199.0/24 | 140.192.8.16 | 54728 | 2018-04-24T11:05:42Z | 2018-04-24T11:05:42Z | 1 | - |

7 peers saw the AS10297 announcements.

Origin each chosen peer has in the 2018-04-24 RIBs for each prefix (exact match; "absent" = no entry):

**rib.20180424.1000.bz2**

| peer | 205.251.192.0/24 | 205.251.193.0/24 | 205.251.194.0/24 | 205.251.195.0/24 | 205.251.196.0/24 | 205.251.197.0/24 | 205.251.198.0/24 | 205.251.199.0/24 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 105.16.0.247 AS37100 | absent | absent | absent | absent | absent | absent | absent | absent |
| 12.0.1.63 AS7018 | absent | absent | absent | absent | absent | absent | absent | absent |
| 129.250.1.71 AS2914 | absent | absent | absent | absent | absent | absent | absent | absent |
| 137.164.16.84 AS2152 | absent | absent | absent | absent | absent | absent | absent | absent |
| 140.192.8.16 AS20130 | absent | absent | absent | absent | absent | absent | absent | absent |
| 147.28.0.3 AS3130 | absent | absent | absent | absent | absent | absent | absent | absent |
| 168.209.255.146 AS3741 | absent | absent | absent | absent | absent | absent | absent | absent |
| 185.209.108.3 AS42013 | absent | absent | absent | absent | absent | absent | absent | absent |
| 198.129.33.85 AS293 | absent | absent | absent | absent | absent | absent | absent | absent |
| 198.58.198.252 AS1403 | absent | absent | absent | absent | absent | absent | absent | absent |
| 202.232.0.3 AS2497 | absent | absent | absent | absent | absent | absent | absent | absent |
| 208.51.134.255 AS3549 | absent | absent | absent | absent | absent | absent | absent | absent |
| 217.192.89.50 AS3303 | absent | absent | absent | absent | absent | absent | absent | absent |
| 37.139.139.17 AS57866 | absent | absent | absent | absent | absent | absent | absent | absent |
| 45.61.0.85 AS22652 | absent | absent | absent | absent | absent | absent | absent | absent |
| 64.71.137.241 AS6939 | absent | absent | absent | absent | absent | absent | absent | absent |
| 91.218.184.60 AS49788 | absent | absent | absent | absent | absent | absent | absent | absent |

**rib.20180424.1200.bz2**

| peer | 205.251.192.0/24 | 205.251.193.0/24 | 205.251.194.0/24 | 205.251.195.0/24 | 205.251.196.0/24 | 205.251.197.0/24 | 205.251.198.0/24 | 205.251.199.0/24 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 105.16.0.247 AS37100 | absent | absent | absent | absent | absent | absent | absent | absent |
| 12.0.1.63 AS7018 | absent | absent | absent | absent | absent | absent | absent | absent |
| 129.250.1.71 AS2914 | absent | absent | absent | absent | absent | absent | absent | absent |
| 137.164.16.84 AS2152 | absent | absent | absent | absent | absent | absent | absent | absent |
| 140.192.8.16 AS20130 | absent | absent | absent | absent | absent | absent | absent | absent |
| 147.28.0.3 AS3130 | absent | absent | absent | absent | absent | absent | absent | absent |
| 168.209.255.146 AS3741 | absent | absent | absent | absent | absent | absent | absent | absent |
| 185.209.108.3 AS42013 | absent | absent | absent | absent | absent | absent | absent | absent |
| 198.129.33.85 AS293 | AS10297 | AS10297 | absent | AS10297 | absent | AS10297 | absent | AS10297 |
| 198.58.198.252 AS1403 | absent | absent | absent | absent | absent | absent | absent | absent |
| 202.232.0.3 AS2497 | absent | absent | absent | absent | absent | absent | absent | absent |
| 208.51.134.255 AS3549 | absent | absent | absent | absent | absent | absent | absent | absent |
| 217.192.89.50 AS3303 | absent | absent | absent | absent | absent | absent | absent | absent |
| 37.139.139.17 AS57866 | absent | absent | absent | absent | absent | absent | absent | absent |
| 45.61.0.85 AS22652 | absent | absent | absent | absent | absent | absent | absent | absent |
| 64.71.137.241 AS6939 | AS10297 | AS10297 | absent | AS10297 | absent | AS10297 | absent | AS10297 |
| 91.218.184.60 AS49788 | absent | absent | absent | absent | absent | absent | absent | absent |

**rib.20180424.1400.bz2**

| peer | 205.251.192.0/24 | 205.251.193.0/24 | 205.251.194.0/24 | 205.251.195.0/24 | 205.251.196.0/24 | 205.251.197.0/24 | 205.251.198.0/24 | 205.251.199.0/24 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 105.16.0.247 AS37100 | absent | absent | absent | absent | absent | absent | absent | absent |
| 12.0.1.63 AS7018 | absent | absent | absent | absent | absent | absent | absent | absent |
| 129.250.1.71 AS2914 | absent | absent | absent | absent | absent | absent | absent | absent |
| 137.164.16.84 AS2152 | absent | absent | absent | absent | absent | absent | absent | absent |
| 140.192.8.16 AS20130 | absent | absent | absent | absent | absent | absent | absent | absent |
| 147.28.0.3 AS3130 | absent | absent | absent | absent | absent | absent | absent | absent |
| 168.209.255.146 AS3741 | absent | absent | absent | absent | absent | absent | absent | absent |
| 185.209.108.3 AS42013 | absent | absent | absent | absent | absent | absent | absent | absent |
| 198.129.33.85 AS293 | absent | absent | absent | absent | absent | absent | absent | absent |
| 198.58.198.252 AS1403 | absent | absent | absent | absent | absent | absent | absent | absent |
| 202.232.0.3 AS2497 | absent | absent | absent | absent | absent | absent | absent | absent |
| 208.51.134.255 AS3549 | absent | absent | absent | absent | absent | absent | absent | absent |
| 217.192.89.50 AS3303 | absent | absent | absent | absent | absent | absent | absent | absent |
| 37.139.139.17 AS57866 | absent | absent | absent | absent | absent | absent | absent | absent |
| 45.61.0.85 AS22652 | absent | absent | absent | absent | absent | absent | absent | absent |
| 64.71.137.241 AS6939 | absent | absent | absent | absent | absent | absent | absent | absent |
| 91.218.184.60 AS49788 | absent | absent | absent | absent | absent | absent | absent | absent |

## 8. GO/NO-GO checklist

| check | measured | result |
| --- | --- | --- |
| Hijack (AS10297 in 205.251.192.0/21) visible to >= 1 chosen peer | visible=true; 7 peers saw it in 2018; 0 same-ASN (other address) matches | PASS |
| Decode >= 20 MB/s compressed per core | 2.9 MB/s | FAIL |
| Budget check: one 6-hour ingest run (24 update files + 3 RIBs) on 1 core <= 30-min job timeout | 27 MB updates at 2.9 MB/s + 241 MB RIBs at 2.0 MB/s = 2.1 min; 28-day backfill at 8 cores: 0.5 h | PASS |
| Compressed updates <= 3 GB/day | 0.11 GB/day | PASS |
| Projected 28-day download <= 60 GB | 30.0 GB | PASS |

The 28-day download counts compressed update and RIB bytes per day (scaled for missing files) x 28. The budget check uses the average compressed size of the day's update files and RIBs and the single-core rates of section 2 (updates and RIBs measured separately); the backfill time is 28 x (96 update files + 12 RIBs) spread evenly over 8 cores, decode only (no download, no index build).

DECISION: GO — Nirmal Raj, 2026-12-01. Decode 20 MB/s check FAIL accepted: budget check shows 2.1 min per 6-hour run and 0.5 h backfill. route-views2 carries no IPv6, so the index is IPv4-only.

## Measured union-level E (Phase 3)

local · 13th Gen Intel(R) Core(TM) i5-13450HX · GOMAXPROCS=16. `go run ./cmd/rrtool reduce -day 2026-11-28` (go1.27.4); raw numbers, with drift per peer: `results/raw/reduce/reduce-2026-11-28.json`.

Window [2026-11-28T00:00:00Z, 2026-11-29T00:00:00Z), 17 peers, 96 of 96 update files, initialised from rib.20261128.0000.bz2. Agreement = equal / (equal + only state + only dump + differ) over (peer, prefix) pairs, measured just before each resync: records stamped before the dump's nominal time are applied, then compared.

| dump | equal | only state | only dump | differ | agreement % |
| --- | --- | --- | --- | --- | --- |
| rib.20261128.0200.bz2 | 18463407 | 0 | 13 | 0 | 99.999930 |
| rib.20261128.0400.bz2 | 18465536 | 5 | 1 | 0 | 99.999968 |
| rib.20261128.0600.bz2 | 18464738 | 0 | 0 | 0 | 100.000000 |
| rib.20261128.0800.bz2 | 18464916 | 0 | 0 | 0 | 100.000000 |
| rib.20261128.1000.bz2 | 18465967 | 0 | 10 | 0 | 99.999946 |
| rib.20261128.1200.bz2 | 18463547 | 8 | 14 | 0 | 99.999881 |
| rib.20261128.1400.bz2 | 18465094 | 4 | 6 | 0 | 99.999946 |
| rib.20261128.1600.bz2 | 18464223 | 0 | 1 | 0 | 99.999995 |
| rib.20261128.1800.bz2 | 18464842 | 16 | 0 | 0 | 99.999913 |
| rib.20261128.2000.bz2 | 18465978 | 0 | 0 | 0 | 100.000000 |
| rib.20261128.2200.bz2 | 18465949 | 0 | 0 | 0 | 100.000000 |
| all dumps | 203114197 | 33 | 45 | 0 | 99.999962 |

| measure | value |
| --- | --- |
| updates decoded (all peers) | 17190747 |
| updates processed (listed peers, in window) | 17055256 |
| records dropped before the window / at or after its end | 0 / 230 |
| session resets (listed peers) | 0 |
| baseline changes (announced prefixes at the init dump) | 1172918 |
| changes indexed, excluding the baseline | 115944 |
| of those, stamped at a resync second | 2 |
| of those, to the empty set / from the empty set | 56432 / 56499 |
| **changes per day, excluding the baseline** | **115944** |
| **projected 28-day E (changes per day x 28)** | **3246432** |
| the same without the 5 prefixes with the most changes | 1385076 |
| projected 28-day E plus one baseline | 4419350 |
| fallback threshold | 5000000 (projected E is below it) |

The 5 prefixes with the most changes hold 57.3% of them: 102.36.198.0/23 (13532), 102.36.196.0/23 (13433), 102.36.196.0/22 (13365), 102.36.197.0/24 (13205), 102.36.198.0/24 (12942). A projection from one day scales whatever flapped that day.

The per-peer sums of section 6 are not an upper bound for this number, contrary to what that section says: they count announcements with a new origin and leave out withdrawals, while the index stores a Change when a prefix disappears and another when it returns.
