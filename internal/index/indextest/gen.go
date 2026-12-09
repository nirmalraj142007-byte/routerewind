// Package indextest has rapid generators for inputs of the index: prefix sets,
// change streams over them, and queries. It does not import the index.
package indextest

import (
	"net/netip"
	"slices"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// MaxPeersSeen is the most peers a generated change is seen by: the listed
// peers of route-views2.
const MaxPeersSeen = 17

// MaxDepth is the largest number of generated prefixes that contain one
// another, the innermost included.
const MaxDepth = 6

// Case is an input for an index and its oracle over the window [Base, End).
type Case struct {
	Base, End int64
	Prefixes  []netip.Prefix
	Sets      [][]uint32 // by set id; 0 is the empty set
	Changes   []reduce.Change
}

// Sets returns the pool of origin sets that generated changes refer to.
func Sets() [][]uint32 {
	return [][]uint32{nil, {64496}, {64497}, {64496, 64497}, {64497, 64498, 4200000000}}
}

// Prefixes generates 2 to 24 distinct masked prefixes of both families, nested
// up to MaxDepth deep, from the default routes to host routes.
func Prefixes() *rapid.Generator[[]netip.Prefix] {
	return rapid.Custom(func(t *rapid.T) []netip.Prefix {
		roots := []netip.Prefix{
			netip.MustParsePrefix(rapid.SampledFrom([]string{
				"0.0.0.0/0", "10.0.0.0/8", "10.128.0.0/9", "128.0.0.0/1", "203.0.113.0/24", "255.255.255.248/29",
			}).Draw(t, "root4")),
			netip.MustParsePrefix(rapid.SampledFrom([]string{
				"::/0", "2000::/3", "2001:db8::/32", "2001:db8:0:ffff::/64", "2001:db8::fff0/124", "8000::/1",
			}).Draw(t, "root6")),
		}
		out := slices.Clone(roots)
		for range rapid.IntRange(0, 22).Draw(t, "children") {
			parent := rapid.SampledFrom(out).Draw(t, "parent")
			p := child(t, parent)
			if !slices.Contains(out, p) && depth(append(slices.Clone(out), p)) <= MaxDepth {
				out = append(out, p)
			}
		}
		return out
	})
}

// child extends parent by some random bits; a host route is returned as it is.
func child(t *rapid.T, parent netip.Prefix) netip.Prefix {
	free := parent.Addr().BitLen() - parent.Bits()
	if free == 0 {
		return parent
	}
	// Mostly a few bits, so that chains get deep; sometimes down to the host,
	// or past the 64-bit half of an IPv6 address.
	add := rapid.OneOf(rapid.IntRange(1, min(free, 3)), rapid.IntRange(1, free), rapid.Just(free)).Draw(t, "add")
	b := parent.Addr().AsSlice()
	for i := range add {
		bit := parent.Bits() + i
		if rapid.Bool().Draw(t, "bit") {
			b[bit/8] |= 0x80 >> (bit % 8)
		}
	}
	a, _ := netip.AddrFromSlice(b)
	return netip.PrefixFrom(a, parent.Bits()+add)
}

// depth returns the length of the longest chain of nested prefixes.
func depth(ps []netip.Prefix) int {
	ps = slices.Clone(ps)
	slices.SortFunc(ps, func(a, b netip.Prefix) int { return a.Bits() - b.Bits() })
	chain := make([]int, len(ps))
	longest := 0
	for i, p := range ps {
		chain[i] = 1
		for j, q := range ps[:i] {
			if q.Bits() < p.Bits() && q.Contains(p.Addr()) {
				chain[i] = max(chain[i], chain[j]+1)
			}
		}
		longest = max(longest, chain[i])
	}
	return longest
}

// Changes generates up to 80 changes over prefixes, in time order within
// [base, end), with Set values below sets. Times of one prefix are strictly
// increasing. A change may repeat the set its prefix already has, and the
// first change of a prefix may be a withdrawal.
func Changes(prefixes []netip.Prefix, base, end int64, sets int) *rapid.Generator[[]reduce.Change] {
	return rapid.Custom(func(t *rapid.T) []reduce.Change {
		var out []reduce.Change
		last := make(map[netip.Prefix]int64)
		now := base
		for range rapid.IntRange(0, 80).Draw(t, "changes") {
			// Often no time passes, so changes share a second (and start at base).
			now += rapid.OneOf(rapid.Just(int64(0)), rapid.Int64Range(0, 5), rapid.Int64Range(0, (end-base)/4)).Draw(t, "dt")
			now = min(now, end-1)
			p := rapid.SampledFrom(prefixes).Draw(t, "prefix")
			if prev, ok := last[p]; ok && prev >= now {
				continue // one change per prefix and second
			}
			last[p] = now
			set := uint32(rapid.IntRange(0, sets-1).Draw(t, "set")) //nolint:gosec // small
			var peers uint8                                         // none for a withdrawal, as the reducer counts
			if set != 0 {
				peers = uint8(rapid.IntRange(1, MaxPeersSeen).Draw(t, "peers")) //nolint:gosec // small
			}
			out = append(out, reduce.Change{
				T:         uint32(now), //nolint:gosec // caller's window is in MRT time range
				Prefix:    p,
				Set:       set,
				PeersSeen: peers,
			})
		}
		return out
	})
}

// Cases generates a window, a prefix set and a change stream over them.
func Cases() *rapid.Generator[Case] {
	return rapid.Custom(func(t *rapid.T) Case {
		c := Case{Base: 1_700_000_000, Sets: Sets()}
		c.End = c.Base + rapid.SampledFrom([]int64{1, 2, 10, 300, 86_400}).Draw(t, "window")
		c.Prefixes = Prefixes().Draw(t, "prefixes")
		c.Changes = Changes(c.Prefixes, c.Base, c.End, len(c.Sets)).Draw(t, "changes")
		return c
	})
}

// Queries generates 1 to 40 queries inside the window of c. Times include
// event times, the second before and after one, Base and End-1; addresses
// include the first and last of a prefix and those just outside it.
func Queries(c Case) *rapid.Generator[[]oracle.Query] {
	return rapid.Custom(func(t *rapid.T) []oracle.Query {
		qs := make([]oracle.Query, rapid.IntRange(1, 40).Draw(t, "queries"))
		for i := range qs {
			qs[i] = oracle.Query{IP: addr(t, rapid.SampledFrom(c.Prefixes).Draw(t, "in")), T: instant(t, c)}
		}
		return qs
	})
}

func instant(t *rapid.T, c Case) int64 {
	kind := rapid.SampledFrom([]string{"event", "event-1", "event+1", "base", "end-1", "any"}).Draw(t, "when")
	var at int64
	switch kind {
	case "base":
		at = c.Base
	case "end-1":
		at = c.End - 1
	case "any":
		at = rapid.Int64Range(c.Base, c.End-1).Draw(t, "t")
	default:
		if len(c.Changes) == 0 {
			return c.Base
		}
		at = int64(rapid.SampledFrom(c.Changes).Draw(t, "change").T)
		switch kind {
		case "event-1":
			at--
		case "event+1":
			at++
		}
	}
	return min(max(at, c.Base), c.End-1)
}

func addr(t *rapid.T, p netip.Prefix) netip.Addr {
	lastB := p.Addr().AsSlice()
	for bit := p.Bits(); bit < len(lastB)*8; bit++ {
		lastB[bit/8] |= 0x80 >> (bit % 8)
	}
	last, _ := netip.AddrFromSlice(lastB)
	a := p.Addr()
	switch rapid.SampledFrom([]string{"first", "last", "before", "after", "inside", "mapped"}).Draw(t, "where") {
	case "last":
		a = last
	case "before":
		a = p.Addr().Prev() // invalid before the first address of all
	case "after":
		a = last.Next()
	case "inside":
		a = child(t, p).Addr()
	case "mapped":
		a = netip.AddrFrom16(a.As16()) // an IPv4 address as ::ffff:a.b.c.d
	}
	if !a.IsValid() {
		return p.Addr()
	}
	return a
}
