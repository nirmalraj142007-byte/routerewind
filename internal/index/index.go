// Package index is the time-travel index: for every prefix a timeline of
// origin-set changes, in flat pointer-free arrays, answering "which origins
// announced this address at time t?".
package index

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"slices"

	"github.com/gaissmai/bart"

	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// Event says that a prefix has origin set Set from T on, until its next event.
// T is in seconds since Index.Base; Set 0 means withdrawn. 8 bytes, no pointers.
type Event struct{ T, Set uint32 }

// Interval is [Start, End) in seconds since Index.Base.
type Interval struct{ Start, End uint32 }

// Index is an immutable index over the window [Base, End). Build makes one;
// any number of goroutines may read it.
//
// Within a prefix T is strictly increasing and adjacent Sets differ; before
// the first event the prefix is withdrawn, so a first event never has Set 0.
type Index struct {
	Gen       uint64
	Base, End int64 // window [Base, End) in Unix seconds

	LPM *bart.Table[uint32] // prefix -> id

	// id -> prefix. Ids are in (family, address, length) order, IPv4 first.
	// Prefixes holds the 4 or 16 address bytes left-aligned, the rest zero.
	// Lens holds family and length, see encodeLen.
	Prefixes [][16]byte
	Lens     []uint8
	Parent   []int32 // nearest strict cover among the prefixes, -1 at a root; see BuildForest

	Off []uint32 // events of id are Ev[Off[id]:Off[id+1]]
	Ev  []Event

	SetOff []uint32 // set s is ASNs[SetOff[s]:SetOff[s+1]]; s = 0 is the empty set
	ASNs   []uint32

	// PeersSeen[k] is how many of the collector's listed peers announced
	// Ev[k]'s set when it began: 0 for a withdrawal, else 1 to the number of
	// peers. Parallel to Ev rather than in Event, so that Event stays 8 bytes.
	PeersSeen []uint8

	// Coverage gaps: spans where input is missing (absent update files,
	// records that failed to decode, collector outages), sorted, disjoint and
	// not touching, in seconds since Base. A Lookup inside one sets Gap.
	Gaps []Interval
}

// Encoding of family and prefix length in a Lens byte. The top bit is the
// family: clear for IPv4 (the low 7 bits are the length, 0..32), set for IPv6
// (the low 7 bits are the length, 0..127). IPv6 has 129 lengths and 7 bits
// hold 128, so /128 is the one exception: it is stored as lenV6Host, which is
// not an IPv4 length.
const (
	lenV6     = 0x80
	lenV6Host = 0x7f
)

func encodeLen(p netip.Prefix) uint8 {
	bits := uint8(p.Bits()) //nolint:gosec // valid prefix: 0..128
	switch {
	case p.Addr().Is4():
		return bits
	case bits == 128:
		return lenV6Host
	default:
		return lenV6 | bits
	}
}

func decodeLen(b uint8) (v6 bool, bits int) {
	switch {
	case b == lenV6Host:
		return true, 128
	case b&lenV6 != 0:
		return true, int(b &^ lenV6)
	default:
		return false, int(b)
	}
}

// Prefix returns the prefix with the given id.
func (ix *Index) Prefix(id uint32) netip.Prefix {
	a := &ix.Prefixes[id]
	v6, bits := decodeLen(ix.Lens[id])
	if v6 {
		return netip.PrefixFrom(netip.AddrFrom16(*a), bits)
	}
	return netip.PrefixFrom(netip.AddrFrom4([4]byte(a[:4])), bits)
}

// comparePrefix orders by (family, address, length), IPv4 first.
func comparePrefix(a, b netip.Prefix) int {
	if c := a.Addr().Compare(b.Addr()); c != 0 { // compares the family first
		return c
	}
	return a.Bits() - b.Bits()
}

// dropped marks a change that does not become an event.
const dropped = math.MaxUint32

// Build builds the index of the window [base, end) from changes, which must be
// in time order per prefix, the origin sets their Set values refer to, and the
// coverage gaps, in Unix seconds like Change.T (see normalizeGaps). An
// event that leaves a prefix's set as it was is dropped, so a withdrawal of a
// prefix not announced before is too.
//
// Two changes of one prefix must not share a second (the reducer collapses
// them): Build fails on that as on times that go backwards.
//
// Each event's PeersSeen is its change's.
//
// O(E) plus O(P log P) to sort the P prefixes; the events are placed by a
// stable two-pass counting sort, never compared.
func Build(base, end int64, changes []reduce.Change, sets [][]uint32, gaps []Interval) (*Index, error) {
	if end <= base || end-base > math.MaxUint32 {
		return nil, fmt.Errorf("index: bad window [%d, %d)", base, end)
	}
	if uint64(len(changes)) >= dropped {
		return nil, fmt.Errorf("index: %d changes do not fit 32-bit offsets", len(changes))
	}
	ix := &Index{Base: base, End: end}
	if err := ix.setSets(sets); err != nil {
		return nil, err
	}

	// Number the prefixes in first-seen order; ids[i] is the number of
	// changes[i]. last* hold the prefix's previous change.
	type state struct {
		t, set uint32
		seen   bool
	}
	number := make(map[netip.Prefix]uint32)
	var prefixes []netip.Prefix
	var last []state
	var count []uint32 // events per number
	ids := make([]uint32, len(changes))
	for i := range changes {
		c := &changes[i]
		if !c.Prefix.IsValid() || c.Prefix != c.Prefix.Masked() {
			return nil, fmt.Errorf("index: change %d: prefix %v is not canonical", i, c.Prefix)
		}
		if int64(c.T) < base || int64(c.T) >= end {
			return nil, fmt.Errorf("index: change %d: time %d is outside the window [%d, %d)", i, c.T, base, end)
		}
		if int(c.Set) >= len(sets) {
			return nil, fmt.Errorf("index: change %d: set %d of %d", i, c.Set, len(sets))
		}
		n, ok := number[c.Prefix]
		if !ok {
			n = uint32(len(prefixes)) //nolint:gosec // at most len(changes)
			number[c.Prefix] = n
			prefixes = append(prefixes, c.Prefix)
			last = append(last, state{})
			count = append(count, 0)
		}
		l := &last[n]
		if l.seen && c.T <= l.t {
			return nil, fmt.Errorf("index: change %d: %v changes at %d, after its change at %d", i, c.Prefix, c.T, l.t)
		}
		if c.Set == l.set {
			ids[i] = dropped
		} else {
			ids[i] = n
			count[n]++
		}
		*l = state{c.T, c.Set, true}
	}

	// Renumber into sorted order: order[id] is the first-seen number.
	order := make([]uint32, len(prefixes))
	for n := range order {
		order[n] = uint32(n) //nolint:gosec // at most len(changes)
	}
	slices.SortFunc(order, func(a, b uint32) int { return comparePrefix(prefixes[a], prefixes[b]) })

	// Prefix sums of the counts in id order; next[n] is where the next event
	// of the prefix numbered n goes.
	ix.LPM = new(bart.Table[uint32])
	ix.Prefixes = make([][16]byte, len(order))
	ix.Lens = make([]uint8, len(order))
	ix.Off = make([]uint32, len(order)+1)
	next := count
	for id, n := range order {
		p := prefixes[n]
		copy(ix.Prefixes[id][:], p.Addr().AsSlice())
		ix.Lens[id] = encodeLen(p)
		ix.LPM.Insert(p, uint32(id)) //nolint:gosec // at most len(changes)
		ix.Off[id+1] = ix.Off[id] + count[n]
		next[n] = ix.Off[id]
	}

	// Place, keeping the order of the changes within a prefix.
	ix.Ev = make([]Event, ix.Off[len(order)])
	ix.PeersSeen = make([]uint8, len(ix.Ev))
	for i, n := range ids {
		if n == dropped {
			continue
		}
		ix.Ev[next[n]] = Event{T: uint32(int64(changes[i].T) - base), Set: changes[i].Set} //nolint:gosec // inside the window
		ix.PeersSeen[next[n]] = changes[i].PeersSeen
		next[n]++
	}
	ix.Gaps = normalizeGaps(nil, gaps, base, end)
	ix.BuildForest()
	return ix, nil
}

// setSets flattens sets, checking that set 0 alone is empty and that each is
// sorted and unique.
func (ix *Index) setSets(sets [][]uint32) error {
	if len(sets) == 0 || len(sets[0]) != 0 {
		return errors.New("index: set 0 must be the empty set")
	}
	total := 0
	for s, set := range sets {
		if s > 0 && len(set) == 0 {
			return fmt.Errorf("index: set %d is empty", s)
		}
		for i := 1; i < len(set); i++ {
			if set[i] <= set[i-1] {
				return fmt.Errorf("index: set %d is not sorted and unique", s)
			}
		}
		total += len(set)
	}
	if uint64(len(sets)) >= math.MaxUint32 || uint64(total) > math.MaxUint32 { //nolint:gosec // a length
		return fmt.Errorf("index: %d sets with %d ASNs do not fit 32-bit offsets", len(sets), total)
	}
	ix.SetOff = make([]uint32, 0, len(sets)+1)
	ix.ASNs = make([]uint32, 0, total)
	ix.SetOff = append(ix.SetOff, 0)
	for _, set := range sets {
		ix.ASNs = append(ix.ASNs, set...)
		ix.SetOff = append(ix.SetOff, uint32(len(ix.ASNs))) //nolint:gosec // checked above
	}
	return nil
}

// Result is the answer to a Lookup. When Found is false only Gap is set.
type Result struct {
	Found   bool
	Prefix  netip.Prefix
	Origins []uint32 // sorted; shared with the index, must not be modified
	// The prefix has had Origins since Since, until Until (exclusive), both
	// Unix seconds. Until is the window's end when no later event is known.
	Since, Until int64
	// PeersSeen is how many listed peers announced Origins at Since.
	PeersSeen uint8
	// Gap: t is in a coverage gap, so the answer may miss changes there.
	Gap bool
}

// Errors of Lookup.
var (
	ErrOutsideWindow = errors.New("index: t outside window")
	ErrInvalidAddr   = errors.New("index: invalid address")
	ErrForest        = errors.New("index: bad parent")
)

func errForest(id int, format string, args ...any) error {
	return fmt.Errorf("%w: prefix %d: %s", ErrForest, id, fmt.Sprintf(format, args...))
}

// Lookup returns the most specific prefix covering ip that is announced at
// Unix second t, and its origins. An IPv4-mapped IPv6 address is looked up as
// IPv4; a zone is ignored.
//
// bart's Lookup finds the most specific indexed prefix covering ip; then the
// walk follows Parent outwards, which visits every indexed prefix covering ip
// from the longest to the shortest. Each timeline is binary-searched for the
// last event at or before t; the first announced one answers. O(LPM + d log m):
// d prefixes on the walk, m events in a timeline. No iterator and no
// allocation: Lookup makes 0 allocations (TestLookupAllocs, BenchmarkLookup
// -benchmem).
func (ix *Index) Lookup(ip netip.Addr, t int64) (Result, error) {
	if t < ix.Base || t >= ix.End {
		return Result{}, ErrOutsideWindow
	}
	if !ip.IsValid() {
		return Result{}, ErrInvalidAddr
	}
	ip = ip.Unmap()
	rel := uint32(t - ix.Base) //nolint:gosec // inside the window
	gap := ix.inGap(rel)

	lpm, ok := ix.LPM.Lookup(ip)
	if !ok {
		return Result{Gap: gap}, nil
	}
	for id := int32(lpm); id >= 0; id = ix.Parent[id] { //nolint:gosec // ids fit int32 (MaxPrefixes)
		first, end := ix.Off[id], ix.Off[id+1]
		// lo becomes the first event after rel.
		lo, hi := first, end
		for lo < hi {
			mid := lo + (hi-lo)/2
			if ix.Ev[mid].T <= rel {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo == first {
			continue // not seen yet
		}
		e := ix.Ev[lo-1]
		if e.Set == 0 {
			continue // withdrawn
		}
		r := Result{
			Found:     true,
			Prefix:    ix.Prefix(uint32(id)), //nolint:gosec // id >= 0
			Origins:   ix.set(e.Set),
			Since:     ix.Base + int64(e.T),
			Until:     ix.End,
			PeersSeen: ix.PeersSeen[lo-1],
			Gap:       gap,
		}
		if lo < end {
			r.Until = ix.Base + int64(ix.Ev[lo].T)
		}
		return r, nil
	}
	return Result{Gap: gap}, nil
}

// inGap reports whether rel (seconds since Base) is in a coverage gap: a
// binary search for the first gap that ends after rel. O(log gaps).
func (ix *Index) inGap(rel uint32) bool {
	lo, hi := 0, len(ix.Gaps)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if ix.Gaps[mid].End <= rel {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo < len(ix.Gaps) && ix.Gaps[lo].Start <= rel
}

// span is an interval [s, e) in Unix seconds.
type span struct{ s, e int64 }

// normalizeGaps returns the gaps of old (relative to its Base; old may be
// nil) and of add (in Unix seconds) inside the window [winBase, winEnd),
// relative to winBase: clipped, sorted, with overlapping and touching gaps joined into
// one. Joining touching gaps makes the result independent of how the input
// was cut into runs, which incremental-equals-full relies on.
func normalizeGaps(old *Index, add []Interval, winBase, winEnd int64) []Interval {
	var all []span
	if old != nil {
		for _, g := range old.Gaps {
			all = append(all, span{old.Base + int64(g.Start), old.Base + int64(g.End)})
		}
	}
	for _, g := range add {
		all = append(all, span{int64(g.Start), int64(g.End)})
	}
	var clipped []span
	for _, g := range all {
		if g.s, g.e = max(g.s, winBase), min(g.e, winEnd); g.s < g.e {
			clipped = append(clipped, g)
		}
	}
	slices.SortFunc(clipped, func(a, b span) int { return cmp.Or(cmp.Compare(a.s, b.s), cmp.Compare(a.e, b.e)) })
	var out []Interval
	for _, g := range clipped {
		s, e := uint32(g.s-winBase), uint32(g.e-winBase) //nolint:gosec // inside the window
		if n := len(out); n > 0 && s <= out[n-1].End {
			out[n-1].End = max(out[n-1].End, e)
			continue
		}
		out = append(out, Interval{Start: s, End: e})
	}
	return out
}

// set returns the ASNs of set s, with no spare capacity to append into.
func (ix *Index) set(s uint32) []uint32 {
	lo, hi := ix.SetOff[s], ix.SetOff[s+1]
	return ix.ASNs[lo:hi:hi]
}

// SHA256 hashes the window and all arrays, each preceded by its length, in
// declaration order. Gen (a label), and LPM and Parent (derived from Prefixes
// and Lens) are not part of it.
func (ix *Index) SHA256() [32]byte {
	h := sha256.New()
	buf := make([]byte, 0, 1<<16)
	flush := func() {
		h.Write(buf) // never fails
		buf = buf[:0]
	}
	room := func(n int) {
		if len(buf)+n > cap(buf) {
			flush()
		}
	}
	u32 := func(v uint32) {
		room(4)
		buf = binary.LittleEndian.AppendUint32(buf, v)
	}
	u64 := func(v uint64) {
		room(8)
		buf = binary.LittleEndian.AppendUint64(buf, v)
	}
	u32s := func(vs []uint32) {
		u64(uint64(len(vs)))
		for _, v := range vs {
			u32(v)
		}
	}

	u64(uint64(ix.Base)) //nolint:gosec // bit pattern
	u64(uint64(ix.End))  //nolint:gosec // bit pattern
	u64(uint64(len(ix.Prefixes)))
	for i := range ix.Prefixes {
		room(16)
		buf = append(buf, ix.Prefixes[i][:]...)
	}
	u64(uint64(len(ix.Lens)))
	flush()
	h.Write(ix.Lens)
	u32s(ix.Off)
	u64(uint64(len(ix.Ev)))
	for _, e := range ix.Ev {
		u32(e.T)
		u32(e.Set)
	}
	u64(uint64(len(ix.PeersSeen)))
	flush()
	h.Write(ix.PeersSeen)
	u32s(ix.SetOff)
	u32s(ix.ASNs)
	u64(uint64(len(ix.Gaps)))
	for _, g := range ix.Gaps {
		u32(g.Start)
		u32(g.End)
	}
	flush()
	return [32]byte(h.Sum(nil))
}
