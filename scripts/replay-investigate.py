#!/usr/bin/env python3
# Kept deliberately independent of the Go parser (internal/mrt): it reads the
# MRT bytes itself, so a result that agrees with ours is a second opinion, and a
# record missing here is missing from the file, not skipped by our code. Do not
# share code with internal/mrt or generate this from it.
"""Read-only look at RouteViews MRT files, to explain replay disagreements.

It shares no code with the Go parser (RFC 6396, 4271, 4760, 8050), so it can
tell a record that is absent from a file from one that we skip. One process,
one core; run it at low priority next to other work:

  nice -n 19 python3 -I scripts/replay-investigate.py peers  DUMP...
  nice -n 19 python3 -I scripts/replay-investigate.py events PEER_IP UPDATES...
  nice -n 19 python3 -I scripts/replay-investigate.py impact PEER_IP PREV_DUMP DUMP UPDATES...
  nice -n 19 python3 -I scripts/replay-investigate.py scan   UPDATES...

The listed peers are read from data/peers.json.
"""

import bz2
import collections
import datetime
import json
import os
import socket
import struct
import sys

PEERS_JSON = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "data", "peers.json")
AS_SET = 0xFFFFFFFE  # as internal/mrt: the path ends in an AS_SET
SILENCE = 120  # seconds without an UPDATE from a peer that count as silent


def when(t):
    return datetime.datetime.fromtimestamp(t, datetime.timezone.utc).strftime("%m-%d %H:%M:%S")


def listed():
    with open(PEERS_JSON) as f:
        return {p["addr"]: p["asn"] for p in json.load(f)}


def records(path):
    """Yields (time, type, subtype, body) of every MRT record of a file."""
    with bz2.open(path, "rb") as f:
        while True:
            h = f.read(12)
            if len(h) < 12:
                return
            t, typ, sub, n = struct.unpack(">IHHI", h)
            body = f.read(n)
            if len(body) < n:
                return
            yield t, typ, sub, body


def address(b):
    return socket.inet_ntop(socket.AF_INET if len(b) == 4 else socket.AF_INET6, b)


def origin_of(attrs, asn_size):
    """The origin AS of a path attribute block, or 0 when there is none."""
    i, path, path4 = 0, None, None
    while i + 3 <= len(attrs):
        flags, typ = attrs[i], attrs[i + 1]
        if flags & 0x10:
            n, i = struct.unpack_from(">H", attrs, i + 2)[0], i + 4
        else:
            n, i = attrs[i + 2], i + 3
        if typ == 2:
            path = last_asn(attrs[i : i + n], asn_size)
        elif typ == 17:
            path4 = last_asn(attrs[i : i + n], 4)
        i += n
    if asn_size == 2 and path4:
        return path4
    return path or 0


def last_asn(b, size):
    i, last = 0, 0
    while i + 2 <= len(b):
        seg, count = b[i], b[i + 1]
        end = i + 2 + count * size
        if count:
            last = AS_SET if seg == 1 else int.from_bytes(b[end - size : end], "big")
        i = end
    return last


def key(v6, bits, raw):
    """A prefix as bytes: family, length, address bytes with host bits cleared."""
    if bits % 8:
        raw = raw[:-1] + bytes([raw[-1] & (0xFF << (8 - bits % 8)) & 0xFF])
    return bytes([v6, bits]) + raw


def show(k):
    v6, bits, raw = k[0], k[1], k[2:]
    return f"{address(raw.ljust(16 if v6 else 4, bytes(1)))}/{bits}"


def rib(path):
    """Yields the peer table [(ip, asn)], then (prefix, [(peer index, attrs)])."""
    for _, typ, sub, b in records(path):
        if typ != 13:
            continue
        if sub == 1:
            i = 6 + struct.unpack_from(">H", b, 4)[0]
            count, i = struct.unpack_from(">H", b, i)[0], i + 2
            peers = []
            for _ in range(count):
                kind = b[i]
                alen, slen = (16 if kind & 1 else 4), (4 if kind & 2 else 2)
                ip = address(b[i + 5 : i + 5 + alen])
                asn = int.from_bytes(b[i + 5 + alen : i + 5 + alen + slen], "big")
                peers.append((ip, asn))
                i += 5 + alen + slen
            yield peers
        elif sub in (2, 4, 8, 10):
            v6, addpath = sub in (4, 10), sub in (8, 10)
            bits = b[4]
            n = (bits + 7) // 8
            prefix = key(v6, bits, b[5 : 5 + n])
            count, i = struct.unpack_from(">H", b, 5 + n)[0], 7 + n
            entries = []
            for _ in range(count):
                idx = (b[i] << 8) | b[i + 1]
                i += 10 if addpath else 6
                alen = (b[i] << 8) | b[i + 1]
                i += 2
                entries.append((idx, b[i : i + alen]))
                i += alen
            yield prefix, entries


def cmd_peers(paths):
    want = listed()
    for path in paths:
        it = rib(path)
        table = next(it)
        count = [0] * len(table)
        for _, entries in it:
            for idx in {i for i, _ in entries}:
                count[idx] += 1
        by_ip = {ip: (asn, count[i]) for i, (ip, asn) in enumerate(table)}
        out = {ip: (by_ip[ip][1] if ip in by_ip else None) for ip in want}
        print(json.dumps({"dump": os.path.basename(path), "peer_table_size": len(table), "routes": out}), flush=True)


def message(typ, sub, body):
    """(peer ip, subtype, BGP4MP body after the peer header), or None."""
    if typ == 17:
        body = body[4:]
    elif typ != 16:
        return None
    size = 4 if sub in (4, 5, 7, 9, 11) else 2
    i = 2 * size + 2
    afi = struct.unpack_from(">H", body, i)[0]
    i += 2
    alen = 4 if afi == 1 else 16
    return address(body[i : i + alen]), sub, body[i + 2 * alen :]


def nlri(b, v6, addpath):
    i = 0
    while i < len(b):
        if addpath:
            i += 4
        bits = b[i]
        n = (bits + 7) // 8
        yield key(v6, bits, b[i + 1 : i + 1 + n])
        i += 1 + n


def update(sub, msg):
    """(withdrawn, announced, origin, end_of_rib) of a BGP UPDATE message."""
    addpath = sub in (8, 9)
    size = 4 if sub in (4, 9) else 2
    wlen = struct.unpack_from(">H", msg, 19)[0]
    withdrawn = list(nlri(msg[21 : 21 + wlen], False, addpath))
    i = 21 + wlen
    alen = struct.unpack_from(">H", msg, i)[0]
    attrs = msg[i + 2 : i + 2 + alen]
    announced = []
    j, eor = 0, not wlen and not alen
    while j + 3 <= len(attrs):
        flags, typ = attrs[j], attrs[j + 1]
        if flags & 0x10:
            n, j = struct.unpack_from(">H", attrs, j + 2)[0], j + 4
        else:
            n, j = attrs[j + 2], j + 3
        v = attrs[j : j + n]
        j += n
        if typ == 14 and v[2] == 1:
            announced += nlri(v[5 + v[3] :], v[1] == 2, addpath)
        elif typ == 15 and v[2] == 1:
            withdrawn += nlri(v[3:], v[1] == 2, addpath)
            eor = eor or len(v) == 3
    announced += nlri(msg[i + 2 + alen :], False, addpath)
    return withdrawn, announced, origin_of(attrs, size), eor


def cmd_events(peer, paths):
    """One peer's silences, what it sent after each, and the state records of all peers."""
    states, types = 0, collections.Counter()
    others = collections.Counter()  # other peers' messages per second
    recent = collections.deque()  # (time, withdrawals) of the peer's last 60 s
    silences, open_after, eors = [], [], []
    first = last = None
    for path in paths:
        for t, typ, sub, body in records(path):
            m = message(typ, sub, body)
            if m is None:
                continue
            ip, sub, msg = m
            if sub in (0, 5):
                states += 1
                continue
            if ip != peer:
                others[t] += 1
                continue
            types[msg[18]] += 1
            if msg[18] != 2:
                continue
            withdrawn, announced, _, eor = update(sub, msg)
            if eor:
                eors.append(t)
            if last is not None and t - last >= SILENCE:
                gap = {"from": last, "to": t, "withdrawn": sum(n for _, n in recent), "seen": set(), "at": {}}
                silences.append(gap)
                open_after.append(gap)
            for gap in open_after:
                for minutes in (5, 15, 60):
                    if t >= gap["to"] + 60 * minutes:
                        gap["at"].setdefault(minutes, len(gap["seen"]))
                if t < gap["to"] + 3600:
                    gap["seen"].update(announced)
            for gap in [g for g in open_after if 60 in g["at"]]:
                gap["seen"] = set()
                open_after.remove(gap)
            recent.append((t, len(withdrawn)))
            while recent and recent[0][0] < t - 60:
                recent.popleft()
            first = first or t
            last = t
    print(f"files {os.path.basename(paths[0])} .. {os.path.basename(paths[-1])} ({len(paths)}): "
          f"state-change records (all peers) {states}; peer's messages by BGP type {dict(types)}; "
          f"End-of-RIB markers at {[when(t) for t in eors]}")
    for g in silences:
        a, b = g["from"], g["to"]
        after = ", ".join(f"{g['at'].get(m, len(g['seen']))} in {m} min" for m in (5, 15, 60))
        print(f"  silent {when(a)} -> {when(b)} ({b - a} s); other peers' messages meanwhile "
              f"{sum(n for t, n in others.items() if a < t < b)}; its withdrawals in the 60 s before {g['withdrawn']}; "
              f"distinct prefixes announced after: {after}")
    if first:
        print(f"  first UPDATE {when(first)}, last {when(last)}")


def cmd_impact(peer, prev, fail, paths):
    """What the replay holds for peer just before the dump, against what the other peers hold."""
    want = listed()

    def table(path, keep_others):
        it = rib(path)
        peers = next(it)
        stamp = next(records(path))[0]
        mine, others = {}, {}
        for prefix, entries in it:
            os_ = set()
            for idx, attrs in entries:
                ip = peers[idx][0]
                if ip == peer:
                    o = origin_of(attrs, 4)
                    if o:
                        mine[prefix] = o
                elif keep_others and ip in want:
                    o = origin_of(attrs, 4)
                    if o:
                        os_.add(o)
            if os_:
                others[prefix] = tuple(os_ | set(others.get(prefix, ())))
        return stamp, mine, others

    _, replay, _ = table(prev, False)
    stamp, dumped, others = table(fail, True)
    last = 0
    for path in paths:
        for t, typ, sub, body in records(path):
            m = message(typ, sub, body)
            if m is None or m[0] != peer or t >= stamp:
                continue
            _, sub, msg = m
            if sub in (0, 5) or msg[18] != 2:
                continue
            last = max(last, t)
            w, a, o, _ = update(sub, msg)
            for p in w:
                replay.pop(p, None)
            for p in a:
                if o:
                    replay[p] = o
    stale = {p: o for p, o in replay.items() if p not in dumped}
    lengths = {0: set(), 1: set()}
    for p in others:
        lengths[p[0]].add(p[1])

    def covering(p):
        v6, bits, raw = p[0], p[1], p[2:]
        for n in sorted((n for n in lengths[v6] if n < bits), reverse=True):
            c = key(v6, n, raw[: (n + 7) // 8])
            if c in others:
                return c
        return None

    count = collections.Counter()
    examples = collections.defaultdict(list)
    for p, o in stale.items():
        if p in others:
            kind = "same origin also from another peer" if o in others[p] else "extra origin no other peer has"
        else:
            c = covering(p)
            if c is None:
                kind = "prefix nobody else has, nothing covers it"
            elif o in others[c]:
                kind = "prefix nobody else has, covering prefix has the same origin"
            else:
                kind = "prefix nobody else has, covering prefix has another origin"
        count[kind] += 1
        if kind != "same origin also from another peer" and len(examples[kind]) < 3:
            c = None if p in others else covering(p)
            examples[kind].append(f"{show(p)} AS{o}; others: " + (str(list(others[p])) if p in others else
                                  (f"{show(c)} {list(others[c])}" if c else "nothing")))
    print(f"peer {peer}, dump {os.path.basename(fail)} (stamped {when(stamp)}): peer's last UPDATE before it {when(last) if last else 'none read'}")
    print(f"  replayed routes {len(replay)}, in the dump {len(dumped)}, only in the replay {len(stale)}")
    for kind, n in count.most_common():
        print(f"  {n:>9}  {kind}")
        for e in examples[kind]:
            print(f"               e.g. {e}")


def cmd_scan(paths):
    """Every record of the files by (type, subtype), and every BGP message by type, all peers."""
    kinds, bgp, peers = collections.Counter(), collections.Counter(), set()
    for i, path in enumerate(paths):
        for _, typ, sub, body in records(path):
            kinds[(typ, sub)] += 1
            m = message(typ, sub, body)
            if m is None:
                continue
            ip, sub, msg = m
            peers.add(ip)
            if sub not in (0, 5):
                bgp[msg[18]] += 1
        if (i + 1) % 20 == 0:
            print(f"  ... {i + 1} of {len(paths)} files", file=sys.stderr, flush=True)
    print(f"{len(paths)} update files, {os.path.basename(paths[0])} .. {os.path.basename(paths[-1])}; {len(peers)} peers")
    print("MRT records by (type, subtype):", dict(sorted(kinds.items())))
    print("state-change records (BGP4MP or BGP4MP_ET, subtype 0 or 5):",
          sum(n for (typ, sub), n in kinds.items() if typ in (16, 17) and sub in (0, 5)))
    print("BGP messages by type (1 OPEN, 2 UPDATE, 3 NOTIFICATION, 4 KEEPALIVE):", dict(sorted(bgp.items())))


if __name__ == "__main__":
    cmd, args = sys.argv[1], sys.argv[2:]
    if cmd == "peers":
        cmd_peers(args)
    elif cmd == "events":
        cmd_events(args[0], args[1:])
    elif cmd == "impact":
        cmd_impact(args[0], args[1], args[2], args[3:])
    elif cmd == "scan":
        cmd_scan(args)
    else:
        sys.exit(__doc__)
