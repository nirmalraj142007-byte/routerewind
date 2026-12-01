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
