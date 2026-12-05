package baseline

import (
	"cmp"
	"encoding/binary"
	"math"
	"net/netip"
	"slices"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// noNext marks the last event of a prefix in the log.
const noNext = math.MaxUint32

// lenV4 is added to an IPv4 prefix length in eventLog.lens, so IPv4 lengths
// are 129..161 and IPv6 lengths 0..128.
const lenV4 = 129

// eventLog is the time-ordered log of non-redundant events that B2b (replay)
// and B2 (answers) share, in the index's layout: each event is the same
// pointer-free 8-byte index.Event (T since base, Set) the index stores. A log
// has to say which prefix each event is for and where that prefix's next
// event is, so two parallel uint32 arrays carry the prefix ID and next link;
// each prefix is stored once, pointer-free, in a prefix table.
type eventLog struct {
	base, end int64

	// Prefix table, by prefix ID: the address as two big-endian words (an
	// IPv4 address in the top 32 bits of addr[0]) and the length (see lenV4).
	addrs [][2]uint64
	lens  []uint8

	// The log in time order: ev[i] for prefix pfx[i], whose next event is
	// ev[next[i]] (noNext if none).
	ev   []index.Event
	pfx  []uint32
	next []uint32
}

// newEventLog builds the log of changes in [base, end), dropping no-ops and
// withdrawals of unseen prefixes. It also returns the prefixes by ID, which
// callers use while building and then drop.
func newEventLog(base, end int64, changes []reduce.Change) (eventLog, []netip.Prefix) {
	ordered := changes
	if !slices.IsSortedFunc(ordered, func(a, b reduce.Change) int { return cmp.Compare(a.T, b.T) }) {
		ordered = slices.Clone(changes)
		slices.SortStableFunc(ordered, func(a, b reduce.Change) int { return cmp.Compare(a.T, b.T) })
	}

	l := eventLog{base: base, end: end}
	type state struct {
		id, lastSet, lastIdx uint32
	}
	byPrefix := make(map[netip.Prefix]state)
	var prefixes []netip.Prefix
	ev := make([]index.Event, 0, len(ordered))
	pfx := make([]uint32, 0, len(ordered))
	next := make([]uint32, 0, len(ordered))
	for i := range ordered {
		ch := &ordered[i]
		if !ch.Prefix.IsValid() || int64(ch.T) < base || int64(ch.T) >= end {
			continue
		}
		p := ch.Prefix.Masked()
		st, seen := byPrefix[p]
		if ch.Set == st.lastSet { // a no-op, or a withdrawal of an unseen prefix
			continue
		}
		if !seen {
			st.id = uint32(len(prefixes)) //nolint:gosec // prefix count fits uint32
			prefixes = append(prefixes, p)
		}
		idx := uint32(len(ev)) //nolint:gosec // event count fits uint32
		if seen {
			next[st.lastIdx] = idx
		}
		ev = append(ev, index.Event{T: uint32(int64(ch.T) - base), Set: ch.Set}) //nolint:gosec // in [base, end)
		pfx = append(pfx, st.id)
		next = append(next, noNext)
		byPrefix[p] = state{id: st.id, lastSet: ch.Set, lastIdx: idx}
	}
	l.ev, l.pfx, l.next = exact(ev), exact(pfx), exact(next)

	l.addrs = make([][2]uint64, len(prefixes))
	l.lens = make([]uint8, len(prefixes))
	for id, p := range prefixes {
		a := p.Addr().As16()
		n := uint8(p.Bits()) //nolint:gosec // 0..128
		if p.Addr().Is4() {
			a4 := p.Addr().As4()
			a = [16]byte{}
			copy(a[:4], a4[:])
			n += lenV4
		}
		l.addrs[id] = [2]uint64{binary.BigEndian.Uint64(a[:8]), binary.BigEndian.Uint64(a[8:])}
		l.lens[id] = n
	}
	return l, prefixes
}

// exact returns s in a slice of exactly its length.
func exact[S ~[]E, E any](s S) S {
	if len(s) == cap(s) {
		return s
	}
	out := make(S, len(s))
	copy(out, s)
	return out
}

func (l *eventLog) bits(id uint32) (v4 bool, bits int) {
	n := int(l.lens[id])
	if n >= lenV4 {
		return true, n - lenV4
	}
	return false, n
}

// covers reports whether prefix id contains the address a (in the prefix
// table's encoding) of the given family.
func (l *eventLog) covers(id uint32, v4 bool, a [2]uint64) bool {
	pv4, bits := l.bits(id)
	if pv4 != v4 {
		return false
	}
	p := l.addrs[id]
	switch {
	case bits == 0:
		return true
	case bits <= 64:
		return (p[0]^a[0])>>(64-bits) == 0
	case p[0] != a[0]:
		return false
	case bits == 128:
		return p[1] == a[1]
	default:
		return (p[1]^a[1])>>(128-bits) == 0
	}
}

func (l *eventLog) prefix(id uint32) netip.Prefix {
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], l.addrs[id][0])
	binary.BigEndian.PutUint64(b[8:], l.addrs[id][1])
	v4, bits := l.bits(id)
	if v4 {
		return netip.PrefixFrom(netip.AddrFrom4([4]byte(b[:4])), bits)
	}
	return netip.PrefixFrom(netip.AddrFrom16(b), bits)
}

func (l *eventLog) answer(evIdx uint32) oracle.Answer {
	e := l.ev[evIdx]
	until := l.end
	if n := l.next[evIdx]; n != noNext {
		until = l.base + int64(l.ev[n].T)
	}
	return oracle.Answer{
		Found:  true,
		Prefix: l.prefix(l.pfx[evIdx]),
		Set:    e.Set,
		Since:  l.base + int64(e.T),
		End:    until,
	}
}
