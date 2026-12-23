# Replay agreement: the three dumps below the target (investigated 2026-12-23)

The figures, categories and verdicts in [replay.md](replay.md) are unchanged: **every dump >= 99.9% is FAIL**.
The limitation behind it, and the future work, are in [docs/design.md](../docs/design.md).
Raw outputs: `results/raw/replay/2026-12-23-investigation-local.txt`, from
`scripts/replay-investigate.py`, a read-only MRT reader that shares no code with our parser. Its
count of stale routes matches the replay's "only in replay" for the 11-20 dump (1,078,353) and is
within 15 and 7 pairs for the other two, which count every peer.

## Confirmed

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

## Effect on lookups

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

## Likely, not proven

- Each silence is a BGP session drop between the peer and the collector. Zero routes, silence and a
  full re-announcement with End-of-RIB all point to it, but no record states it, and the cause is
  unknown.
- AS6939 withdrew much of its table just before it went silent, which suggests it was losing
  routes before the session ended.
- The collector dumps updates only (FRR's
  [`dump bgp updates`](https://docs.frrouting.org/en/latest/bgp.html) writes "only BGP updates
  messages", `dump bgp all` writes events too). We have not seen route-views2's configuration.

## Not looked at

- The other 9,374 disagreements, spread over the other 333 dumps.
- How many drops in the window start and end between two dumps.

RouteViews data is licensed CC BY 4.0 (University of Oregon RouteViews).
