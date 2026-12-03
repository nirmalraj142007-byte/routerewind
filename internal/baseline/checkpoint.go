package baseline

import (
	"cmp"
	"encoding/binary"
	"math"
	"net/netip"
	"slices"

	"github.com/gaissmai/bart"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// noNext marks the last event of a prefix in the log.
const noNext = math.MaxUint32

// lenV4 is added to an IPv4 prefix length in Checkpoint.lens, so IPv4 lengths
// are 129..161 and IPv6 lengths 0..128.
const lenV4 = 129

type cpPoint struct {
	t   uint32 // seconds since base
	idx uint32 // first log entry not applied to tbl
	tbl *bart.Table[uint32]
}

// Checkpoint is baseline B2b: persistent bart.Table snapshots retained every k
// events, paired with a replay scan of the intervening events at lookup time.
//
// The replay log is held in the index's layout: each logged event is the same
// pointer-free 8-byte index.Event (T since base, Set) the index stores. A log
// has to say which prefix each event is for and where that prefix's next event
// is, so two parallel uint32 arrays carry the prefix ID and next link; each
// prefix is stored once, pointer-free, in a prefix table.
type Checkpoint struct {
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

	points []cpPoint // strictly increasing t
}

// NewCheckpoint builds a B2b checkpoint-plus-replay structure over [base, end),
// retaining a persistent bart table every k non-redundant events. Intermediate
// persistent versions are dropped, and so is any checkpoint that no time can
// select: of several checkpoints at one second, a lookup always takes the
// last, so only that one is kept.
func NewCheckpoint(base, end int64, changes []reduce.Change, k int) *Checkpoint {
	k = max(k, 1)
	ordered := changes
	if !slices.IsSortedFunc(ordered, func(a, b reduce.Change) int { return cmp.Compare(a.T, b.T) }) {
		ordered = slices.Clone(changes)
		slices.SortStableFunc(ordered, func(a, b reduce.Change) int { return cmp.Compare(a.T, b.T) })
	}

	c := &Checkpoint{base: base, end: end}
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
	c.ev, c.pfx, c.next = exact(ev), exact(pfx), exact(next)

	c.addrs = make([][2]uint64, len(prefixes))
	c.lens = make([]uint8, len(prefixes))
	for id, p := range prefixes {
		a := p.Addr().As16()
		l := uint8(p.Bits()) //nolint:gosec // 0..128
		if p.Addr().Is4() {
			a4 := p.Addr().As4()
			a = [16]byte{}
			copy(a[:4], a4[:])
			l += lenV4
		}
		c.addrs[id] = [2]uint64{binary.BigEndian.Uint64(a[:8]), binary.BigEndian.Uint64(a[8:])}
		c.lens[id] = l
	}

	c.points = make([]cpPoint, 0, 1+len(c.ev)/k)
	cur := new(bart.Table[uint32])
	c.addPoint(cpPoint{t: 0, idx: 0, tbl: cur})
	for i := range c.ev {
		p := prefixes[c.pfx[i]]
		if c.ev[i].Set == 0 {
			cur = cur.DeletePersist(p)
		} else {
			cur = cur.InsertPersist(p, uint32(i)) //nolint:gosec // i >= 0
		}
		if (i+1)%k == 0 {
			c.addPoint(cpPoint{t: c.ev[i].T, idx: uint32(i + 1), tbl: cur}) //nolint:gosec // event count fits uint32
		}
	}
	c.points = exact(c.points)
	return c
}

// addPoint appends pt, replacing the last checkpoint if it has the same time:
// Lookup takes the last checkpoint at or before t, so that one could never be
// selected.
func (c *Checkpoint) addPoint(pt cpPoint) {
	if n := len(c.points); n > 0 && c.points[n-1].t == pt.t {
		c.points[n-1] = pt
		return
	}
	c.points = append(c.points, pt)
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

func (c *Checkpoint) bits(id uint32) (v4 bool, bits int) {
	l := int(c.lens[id])
	if l >= lenV4 {
		return true, l - lenV4
	}
	return false, l
}

// covers reports whether prefix id contains the address a (in the prefix
// table's encoding) of the given family.
func (c *Checkpoint) covers(id uint32, v4 bool, a [2]uint64) bool {
	pv4, bits := c.bits(id)
	if pv4 != v4 {
		return false
	}
	p := c.addrs[id]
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

func (c *Checkpoint) prefix(id uint32) netip.Prefix {
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], c.addrs[id][0])
	binary.BigEndian.PutUint64(b[8:], c.addrs[id][1])
	v4, bits := c.bits(id)
	if v4 {
		return netip.PrefixFrom(netip.AddrFrom4([4]byte(b[:4])), bits)
	}
	return netip.PrefixFrom(netip.AddrFrom16(b), bits)
}

// Lookup binary-searches the last checkpoint at or before t, scans events from
// that checkpoint up to t recording overrides per prefix length for prefixes
// containing ip, and returns the most specific announced prefix.
func (c *Checkpoint) Lookup(ip netip.Addr, t int64) (oracle.Answer, error) {
	if t < c.base || t >= c.end {
		return oracle.Answer{}, index.ErrOutsideWindow
	}
	if !ip.IsValid() {
		return oracle.Answer{}, index.ErrInvalidAddr
	}
	ip = ip.Unmap().WithZone("")
	rel := uint32(t - c.base) //nolint:gosec // in [base, end)

	var a [2]uint64
	v4 := ip.Is4()
	if v4 {
		a4 := ip.As4()
		a[0] = uint64(binary.BigEndian.Uint32(a4[:])) << 32
	} else {
		a16 := ip.As16()
		a = [2]uint64{binary.BigEndian.Uint64(a16[:8]), binary.BigEndian.Uint64(a16[8:])}
	}

	// Binary search the last checkpoint with point.t <= t.
	lo, hi := 0, len(c.points)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if c.points[mid].t <= rel {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	pt := &c.points[lo-1]

	// Scan events from checkpoint up to t, keeping only prefixes containing ip.
	var overrides [129]uint32 // 1-based event index (evIdx + 1) by prefix length
	maxBit, minBit := -1, 129
	for j := pt.idx; int(j) < len(c.ev) && c.ev[j].T <= rel; j++ {
		id := c.pfx[j]
		if c.covers(id, v4, a) {
			_, bits := c.bits(id)
			overrides[bits] = j + 1
			maxBit = max(maxBit, bits)
			minBit = min(minBit, bits)
		}
	}

	host := netip.PrefixFrom(ip, ip.BitLen())
	if maxBit < 0 {
		_, evIdx, ok := pt.tbl.LookupPrefixLPM(host)
		if !ok {
			return oracle.Answer{}, nil
		}
		return c.answer(evIdx), nil
	}

	// Merge overrides (longest first) with checkpoint supernets (longest first).
	prevL := ip.BitLen() + 1
	for _, supIdx := range pt.tbl.Supernets(host) {
		_, supBits := c.bits(c.pfx[supIdx])
		if ans, ok := c.firstOverride(overrides[:], prevL-1, max(supBits+1, minBit), maxBit); ok {
			return ans, nil
		}
		if ov := overrides[supBits]; ov != 0 {
			if c.ev[ov-1].Set != 0 {
				return c.answer(ov - 1), nil
			}
		} else {
			return c.answer(supIdx), nil
		}
		prevL = supBits
	}
	if ans, ok := c.firstOverride(overrides[:], prevL-1, minBit, maxBit); ok {
		return ans, nil
	}
	return oracle.Answer{}, nil
}

func (c *Checkpoint) firstOverride(overrides []uint32, hi, lo, maxBit int) (oracle.Answer, bool) {
	hi = min(hi, maxBit)
	for l := hi; l >= lo; l-- {
		if ov := overrides[l]; ov != 0 {
			if c.ev[ov-1].Set != 0 {
				return c.answer(ov - 1), true
			}
		}
	}
	return oracle.Answer{}, false
}

func (c *Checkpoint) answer(evIdx uint32) oracle.Answer {
	e := c.ev[evIdx]
	until := c.end
	if n := c.next[evIdx]; n != noNext {
		until = c.base + int64(c.ev[n].T)
	}
	return oracle.Answer{
		Found:  true,
		Prefix: c.prefix(c.pfx[evIdx]),
		Set:    e.Set,
		Since:  c.base + int64(e.T),
		End:    until,
	}
}
