package detect

// A brute-force detector, the reference Detect is tested against. It shares
// nothing with Detect but the definition of a conflict: it does not read the
// index (no Parent, Off, Ev or interned set lists), does not build
// effective-ancestor timelines, and does not intersect sorted lists. It works
// on the raw change stream and netip containment, one child at a time:
//
//  1. the ancestors of c are every prefix of the stream that strictly
//     contains it (same family, shorter);
//  2. the elementary intervals are cut at every event time of c and of all
//     its ancestors inside [from, to);
//  3. in each one, c's set and the set of its nearest announced ancestor are
//     read by replaying their changes from the start;
//  4. a piece is a conflict when both are announced and c's set is not a
//     subset of the ancestor's; touching pieces with the same (child,
//     ancestor, child set, ancestor set) are merged.

import (
	"cmp"
	"context"
	"math"
	"net/netip"
	"slices"
	"testing"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// row is a conflict named by prefixes instead of index ids.
type row struct {
	child, anc netip.Prefix
	cs, as     uint32
	start, end int64
	peers      uint8
	addrs      uint64
}

// bruteDetect returns the conflicts in [from, to) clipped to [base, end),
// ordered by child prefix, then start.
func bruteDetect(changes []reduce.Change, sets [][]uint32, base, end, from, to int64) []row {
	lo, hi := max(from, base), min(to, end)
	if lo >= hi {
		return nil
	}
	// Each prefix's changes in stream order. A change to the set the prefix
	// already has is no change; the first one keeps its peers count.
	type change struct {
		t     int64
		set   uint32
		peers uint8
	}
	byPrefix := map[netip.Prefix][]change{}
	var prefixes []netip.Prefix
	for _, c := range changes {
		hist, ok := byPrefix[c.Prefix]
		if !ok {
			prefixes = append(prefixes, c.Prefix)
		}
		cur := uint32(0)
		if len(hist) > 0 {
			cur = hist[len(hist)-1].set
		}
		if c.Set != cur {
			byPrefix[c.Prefix] = append(hist, change{int64(c.T), c.Set, c.PeersSeen})
		} else if !ok {
			byPrefix[c.Prefix] = nil
		}
	}
	// at replays p's changes up to t.
	at := func(p netip.Prefix, t int64) (set uint32, peers uint8) {
		for _, c := range byPrefix[p] {
			if c.t > t {
				break
			}
			set, peers = c.set, c.peers
		}
		return set, peers
	}
	subset := func(child, anc uint32) bool {
		in := map[uint32]bool{}
		for _, a := range sets[anc] {
			in[a] = true
		}
		for _, c := range sets[child] {
			if !in[c] {
				return false
			}
		}
		return true
	}
	addresses := func(p netip.Prefix) uint64 {
		host := p.Addr().BitLen() - p.Bits()
		if p.Addr().Is6() && host > 64 {
			host = 64
		}
		if host >= 64 {
			return math.MaxUint64
		}
		return uint64(1) << host
	}

	var out []row
	for _, c := range prefixes {
		var ancs []netip.Prefix
		for _, q := range prefixes {
			if q.Addr().Is4() == c.Addr().Is4() && q.Bits() < c.Bits() && q.Contains(c.Addr()) {
				ancs = append(ancs, q)
			}
		}
		if len(ancs) == 0 {
			continue
		}
		slices.SortFunc(ancs, func(a, b netip.Prefix) int { return b.Bits() - a.Bits() }) // nearest first

		cuts := []int64{lo, hi}
		for _, p := range append([]netip.Prefix{c}, ancs...) {
			for _, ch := range byPrefix[p] {
				if ch.t > lo && ch.t < hi {
					cuts = append(cuts, ch.t)
				}
			}
		}
		slices.Sort(cuts)
		cuts = slices.Compact(cuts)

		var last *row
		for i := 0; i+1 < len(cuts); i++ {
			s, e := cuts[i], cuts[i+1]
			cs, peers := at(c, s)
			var anc netip.Prefix
			var as uint32
			for _, q := range ancs {
				if qs, _ := at(q, s); qs != 0 {
					anc, as = q, qs
					break
				}
			}
			if cs == 0 || as == 0 || subset(cs, as) {
				last = nil
				continue
			}
			if last != nil && last.anc == anc && last.cs == cs && last.as == as && last.end == s {
				last.end = e
				continue
			}
			out = append(out, row{c, anc, cs, as, s, e, peers, addresses(c)})
			last = &out[len(out)-1]
		}
	}
	sortRows(out)
	return out
}

func sortRows(rs []row) {
	slices.SortFunc(rs, func(a, b row) int {
		if c := a.child.Addr().Compare(b.child.Addr()); c != 0 {
			return c
		}
		if c := cmp.Compare(a.child.Bits(), b.child.Bits()); c != 0 {
			return c
		}
		return cmp.Compare(a.start, b.start)
	})
}

// detectRows runs Detect and names its conflicts by prefix. It fails when
// the output is not ordered by (child id, start).
func detectRows(t interface {
	Helper()
	Fatalf(string, ...any)
}, ix *index.Index, from, to int64, gallop bool) ([]row, Stats) {
	t.Helper()
	cs, st, err := Detect(context.Background(), ix, from, to, Options{NoGallop: !gallop})
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	out := make([]row, len(cs))
	for i, x := range cs {
		if i > 0 && (cs[i-1].Child > x.Child || cs[i-1].Child == x.Child && cs[i-1].Start >= x.Start) {
			t.Fatalf("output not ordered by (child, start) at %d", i)
		}
		out[i] = row{
			ix.Prefix(uint32(x.Child)), ix.Prefix(uint32(x.Ancestor)), //nolint:gosec // ids >= 0
			x.ChildSet, x.AncSet, x.Start, x.End, x.PeersSeen, x.Addresses,
		}
	}
	sortRows(out)
	return out, st
}

// forest is an input for the property test: a window, a scan range inside
// or around it, and a change stream over a prefix forest.
type forest struct {
	Base, End, From, To int64
	Prefixes            []netip.Prefix
	Sets                [][]uint32
	Changes             []reduce.Change
}

const (
	forestMaxPrefixes = 200
	forestMaxEvents   = 2000
	forestMaxDepth    = 6
)

// forestPrefixes generates 2 to 200 distinct prefixes of both families in
// nested trees at most 6 deep. depth[i] counts the prefixes that contain
// prefixes[i], itself included, which in a set of prefixes (any two are
// nested or disjoint) is the longest chain ending at it.
func forestPrefixes(t *rapid.T) []netip.Prefix {
	var out []netip.Prefix
	var depth []int
	add := func(p netip.Prefix) {
		if slices.Contains(out, p) {
			return
		}
		d := 1
		for i, q := range out {
			switch {
			case q.Addr().Is4() != p.Addr().Is4():
			case q.Bits() < p.Bits() && q.Contains(p.Addr()):
				d++
			case p.Bits() < q.Bits() && p.Contains(q.Addr()) && depth[i]+1 > forestMaxDepth:
				return
			}
		}
		if d > forestMaxDepth {
			return
		}
		for i, q := range out {
			if q.Addr().Is4() == p.Addr().Is4() && p.Bits() < q.Bits() && p.Contains(q.Addr()) {
				depth[i]++
			}
		}
		out, depth = append(out, p), append(depth, d)
	}
	roots := []string{
		"0.0.0.0/0", "10.0.0.0/8", "10.128.0.0/9", "128.0.0.0/1", "203.0.113.0/24", "255.255.255.248/29",
		"::/0", "2000::/3", "2001:db8::/32", "2001:db8:0:ffff::/64", "2001:db8::fff0/124", "8000::/1",
	}
	for range rapid.IntRange(2, 6).Draw(t, "roots") {
		add(netip.MustParsePrefix(rapid.SampledFrom(roots).Draw(t, "root")))
	}
	// Half the cases small (easy to read when shrunk), half near the limit.
	tries := rapid.OneOf(rapid.IntRange(0, 40), rapid.IntRange(forestMaxPrefixes, 2*forestMaxPrefixes)).Draw(t, "children")
	for range tries {
		if len(out) == forestMaxPrefixes {
			break
		}
		add(extend(t, rapid.SampledFrom(out).Draw(t, "parent")))
	}
	return out
}

// extend returns parent with some random bits added: mostly 1 to 3, so
// chains get deep, sometimes down to a host route.
func extend(t *rapid.T, parent netip.Prefix) netip.Prefix {
	free := parent.Addr().BitLen() - parent.Bits()
	if free == 0 {
		return parent
	}
	n := rapid.OneOf(rapid.IntRange(1, min(free, 3)), rapid.IntRange(1, min(free, 3)), rapid.IntRange(1, free)).Draw(t, "add")
	b := parent.Addr().AsSlice()
	for i := range n {
		bit := parent.Bits() + i
		if rapid.Bool().Draw(t, "bit") {
			b[bit/8] |= 0x80 >> (bit % 8)
		}
	}
	a, _ := netip.AddrFromSlice(b)
	return netip.PrefixFrom(a, parent.Bits()+n)
}

// forests generates forest inputs: up to 2,000 changes over up to 200
// prefixes, in time order with at most one change per prefix and second;
// some repeat the prefix's set and some withdraw a prefix that was never
// announced. The scan range is the window, a part of it, or runs past it.
func forests() *rapid.Generator[forest] {
	return rapid.Custom(func(t *rapid.T) forest {
		f := forest{Base: 1_700_000_000, Sets: indextest.Sets()}
		span := rapid.SampledFrom([]int64{2, 30, 600, 3600, 86_400}).Draw(t, "window")
		f.End = f.Base + span
		f.Prefixes = forestPrefixes(t)
		n := rapid.OneOf(rapid.IntRange(0, 300), rapid.IntRange(forestMaxEvents/2, forestMaxEvents)).Draw(t, "events")
		step := max(1, 2*span/int64(max(n, 1)))
		last := map[netip.Prefix]int64{}
		now := f.Base
		for range n {
			now = min(now+rapid.OneOf(rapid.Just(int64(0)), rapid.Int64Range(0, step)).Draw(t, "dt"), f.End-1)
			p := f.Prefixes[rapid.IntRange(0, len(f.Prefixes)-1).Draw(t, "prefix")]
			if prev, ok := last[p]; ok && prev >= now {
				continue
			}
			last[p] = now
			set := uint32(rapid.IntRange(0, len(f.Sets)-1).Draw(t, "set")) //nolint:gosec // small
			var peers uint8
			if set != 0 {
				peers = uint8(rapid.IntRange(1, indextest.MaxPeersSeen).Draw(t, "peers")) //nolint:gosec // small
			}
			f.Changes = append(f.Changes, reduce.Change{T: uint32(now), Prefix: p, Set: set, PeersSeen: peers}) //nolint:gosec // MRT time range
		}
		switch rapid.SampledFrom([]string{"window", "inside", "around"}).Draw(t, "scan") {
		case "window":
			f.From, f.To = f.Base, f.End
		case "inside":
			f.From = rapid.Int64Range(f.Base, f.End-1).Draw(t, "from")
			f.To = rapid.Int64Range(f.From, f.End).Draw(t, "to")
		default:
			f.From = rapid.Int64Range(f.Base-span, f.End+1).Draw(t, "from")
			f.To = rapid.Int64Range(f.From-1, f.End+span).Draw(t, "to")
		}
		return f
	})
}

// TestProp_DetectMatchesBrute: on random forests (both families, up to 6
// deep, up to 200 prefixes and 2,000 changes) and scan ranges, Detect, with
// and without galloping, returns exactly the brute force's conflicts. Run
// with -rapid.checks=1000 for the Phase 17 acceptance.
func TestProp_DetectMatchesBrute(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		f := forests().Draw(t, "forest")
		ix, err := index.Build(f.Base, f.End, f.Changes, f.Sets, nil)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		if err := ix.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
		want := bruteDetect(f.Changes, f.Sets, f.Base, f.End, f.From, f.To)
		for _, g := range []bool{true, false} {
			got, st := detectRows(t, ix, f.From, f.To, g)
			if !slices.Equal(got, want) {
				t.Fatalf("gallop=%v (%+v): %d conflicts, brute force %d\n got  %v\n want %v",
					g, st, len(got), len(want), got, want)
			}
		}
	})
}

// TestProp_DetectEqualsBruteForce runs the same comparison on the index's
// own generator (indextest.Cases), over the whole window.
func TestProp_DetectEqualsBruteForce(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		c := indextest.Cases().Draw(t, "case")
		ix, err := index.Build(c.Base, c.End, c.Changes, c.Sets, nil)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		want := bruteDetect(c.Changes, c.Sets, c.Base, c.End, c.Base, c.End)
		for _, g := range []bool{false, true} {
			got, st := detectRows(t, ix, c.Base, c.End, g)
			if !slices.Equal(got, want) {
				t.Fatalf("gallop=%v (%+v):\n got  %v\n want %v", g, st, got, want)
			}
		}
	})
}

// TestBruteDetect pins the brute force itself on hand-checked cases, so a
// bug in it cannot hide behind agreement with Detect.
func TestBruteDetect(t *testing.T) {
	sets := [][]uint32{nil, {1}, {2}, {1, 2}}
	p := netip.MustParsePrefix
	ch := func(pfx string, at uint32, set uint32, peers uint8) reduce.Change {
		return reduce.Change{T: at, Prefix: p(pfx), Set: set, PeersSeen: peers}
	}
	changes := []reduce.Change{
		ch("10.0.0.0/8", 0, 1, 10),
		ch("10.1.0.0/16", 0, 1, 10),
		ch("10.1.1.0/24", 100, 2, 5),
		ch("10.1.1.0/24", 150, 2, 7), // repeat: no change, peers stay 5
		ch("10.1.0.0/16", 300, 0, 0), // the /8 takes over
		ch("10.1.1.0/24", 500, 3, 6), // {1, 2} is not a subset of {1}
		ch("10.1.1.0/24", 600, 1, 6), // {1}: a subset, no conflict
		ch("10.2.0.0/16", 700, 2, 3), // no announced ancestor? the /8 is
		ch("10.0.0.0/8", 800, 0, 0),  // withdrawn: no ancestor left
	}
	got := bruteDetect(changes, sets, 0, 1000, 0, 1000)
	want := []row{
		{p("10.1.1.0/24"), p("10.1.0.0/16"), 2, 1, 100, 300, 5, 256},
		{p("10.1.1.0/24"), p("10.0.0.0/8"), 2, 1, 300, 500, 5, 256},
		{p("10.1.1.0/24"), p("10.0.0.0/8"), 3, 1, 500, 600, 6, 256},
		{p("10.2.0.0/16"), p("10.0.0.0/8"), 2, 1, 700, 800, 3, 65536},
	}
	sortRows(want)
	if !slices.Equal(got, want) {
		t.Fatalf("bruteDetect =\n %v\nwant\n %v", got, want)
	}
	if got := bruteDetect(changes, sets, 0, 1000, 250, 550); !slices.Equal(got, []row{
		{p("10.1.1.0/24"), p("10.1.0.0/16"), 2, 1, 250, 300, 5, 256},
		{p("10.1.1.0/24"), p("10.0.0.0/8"), 2, 1, 300, 500, 5, 256},
		{p("10.1.1.0/24"), p("10.0.0.0/8"), 3, 1, 500, 550, 6, 256},
	}) {
		t.Fatalf("scan [250, 550): %v", got)
	}
}
