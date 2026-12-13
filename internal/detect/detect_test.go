package detect

import (
	"cmp"
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// poolSets is a small set table: 1 = {1}, 2 = {2}, 3 = {1, 2}, 4 = {3}.
var poolSets = [][]uint32{nil, {1}, {2}, {1, 2}, {3}}

func poolSubset(child, anc uint32) bool {
	for _, x := range poolSets[child] {
		if !slices.Contains(poolSets[anc], x) {
			return false
		}
	}
	return true
}

func TestOverlay(t *testing.T) {
	tests := []struct {
		name           string
		own, anc, want []Seg
	}{
		{"both empty", nil, nil, nil},
		{"own only", []Seg{{10, 20, 1}}, nil, []Seg{{10, 20, 1}}},
		{"anc only", nil, []Seg{{10, 20, 2}}, []Seg{{10, 20, 2}}},
		{"own inside anc splits it", []Seg{{10, 20, 1}}, []Seg{{0, 30, 2}},
			[]Seg{{0, 10, 2}, {10, 20, 1}, {20, 30, 2}}},
		{"own covers anc", []Seg{{0, 30, 1}}, []Seg{{10, 20, 2}}, []Seg{{0, 30, 1}}},
		{"touching, not overlapping", []Seg{{10, 20, 1}}, []Seg{{0, 10, 2}, {20, 30, 3}},
			[]Seg{{0, 10, 2}, {10, 20, 1}, {20, 30, 3}}},
		{"same set kept apart", []Seg{{10, 20, 1}}, []Seg{{0, 30, 1}},
			[]Seg{{0, 10, 1}, {10, 20, 1}, {20, 30, 1}}},
		{"anc spans two own gaps", []Seg{{10, 20, 1}, {30, 40, 1}}, []Seg{{5, 35, 2}, {45, 50, 3}},
			[]Seg{{5, 10, 2}, {10, 20, 1}, {20, 30, 2}, {30, 40, 1}, {45, 50, 3}}},
		{"anc gaps stay gaps", []Seg{{10, 20, 1}}, []Seg{{0, 5, 2}, {25, 30, 2}},
			[]Seg{{0, 5, 2}, {10, 20, 1}, {25, 30, 2}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Overlay(tt.own, tt.anc); !slices.Equal(got, tt.want) {
				t.Fatalf("Overlay = %v, want %v", got, tt.want)
			}
		})
	}
}

func collect(child, anc []Seg, gallop bool) ([]Conflict, Stats) {
	var out []Conflict
	var st Stats
	Intersect(child, anc, poolSubset, func(c Conflict) { out = append(out, c) }, &st, gallop)
	return out, st
}

func TestIntersect(t *testing.T) {
	c := func(cs, as uint32, s, e int64) Conflict { return Conflict{ChildSet: cs, AncSet: as, Start: s, End: e} }
	tests := []struct {
		name       string
		child, anc []Seg
		want       []Conflict
	}{
		{"empty child", nil, []Seg{{0, 10, 1}}, nil},
		{"empty anc", []Seg{{0, 10, 2}}, nil, nil},
		{"overlap", []Seg{{5, 15, 2}}, []Seg{{0, 10, 1}}, []Conflict{c(2, 1, 5, 10)}},
		{"touching only", []Seg{{10, 20, 2}}, []Seg{{0, 10, 1}, {20, 30, 1}}, nil},
		{"same set", []Seg{{0, 10, 1}}, []Seg{{0, 10, 1}}, nil},
		{"subset set", []Seg{{0, 10, 1}}, []Seg{{0, 10, 3}}, nil},
		{"superset set conflicts", []Seg{{0, 10, 3}}, []Seg{{0, 10, 1}}, []Conflict{c(3, 1, 0, 10)}},
		{"split by ancestor changes", []Seg{{0, 30, 2}}, []Seg{{0, 10, 1}, {10, 20, 3}, {20, 30, 4}},
			[]Conflict{c(2, 1, 0, 10), c(2, 4, 20, 30)}},
		{"several child segments", []Seg{{0, 5, 4}, {8, 12, 1}, {20, 25, 4}}, []Seg{{2, 22, 1}},
			[]Conflict{c(4, 1, 2, 5), c(4, 1, 20, 22)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, g := range []bool{false, true} {
				got, _ := collect(tt.child, tt.anc, g)
				if !slices.Equal(got, tt.want) {
					t.Fatalf("gallop=%v: Intersect = %v, want %v", g, got, tt.want)
				}
			}
		})
	}
}

// segs generates n sorted, non-overlapping segments (touching allowed) after
// time 0 with sets from poolSets.
func segs(t *rapid.T, label string, n int) []Seg {
	out := make([]Seg, 0, n)
	now := int64(0)
	for range n {
		now += rapid.Int64Range(0, 6).Draw(t, label+"-gap")
		end := now + rapid.Int64Range(1, 8).Draw(t, label+"-len")
		out = append(out, Seg{now, end, uint32(rapid.IntRange(1, len(poolSets)-1).Draw(t, label+"-set"))}) //nolint:gosec // small
		now = end
	}
	return out
}

// skewed generates a long list of s*k unit-spaced segments and a short list
// of s segments, the i-th placed around the long list's segment i*k + k/4 to
// i*k + 3k/4, so the walk skips at least k/4 long segments between two short
// ones: the regime galloping is for.
func skewed(t *rapid.T) (short, long []Seg) {
	s := rapid.IntRange(1, 8).Draw(t, "short")
	k := rapid.IntRange(gallopRatio*8, gallopRatio*32).Draw(t, "ratio")
	set := func(label string) uint32 {
		return uint32(rapid.IntRange(1, len(poolSets)-1).Draw(t, label)) //nolint:gosec // small
	}
	for i := range s * k {
		w := rapid.Int64Range(5, 10).Draw(t, "width") // 10: touches the next
		long = append(long, Seg{int64(10 * i), int64(10*i) + w, set("lset")})
	}
	for i := range s {
		p := rapid.IntRange(i*k+k/4, i*k+k/2).Draw(t, "at")
		q := rapid.IntRange(1, k/4).Draw(t, "span")
		start := int64(10*p) + rapid.Int64Range(0, 9).Draw(t, "off")
		short = append(short, Seg{start, int64(10*(p+q)) + rapid.Int64Range(0, 9).Draw(t, "off2"), set("sset")})
	}
	return short, long
}

func TestGallopEqualsTwoPointer(t *testing.T) {
	t.Run("skewed", func(t *testing.T) {
		rapid.Check(t, func(t *rapid.T) {
			short, long := skewed(t)
			child, anc := short, long
			if rapid.Bool().Draw(t, "long child") {
				child, anc = long, short
			}
			plain, stPlain := collect(child, anc, false)
			fast, stFast := collect(child, anc, true)
			if !slices.Equal(plain, fast) {
				t.Fatalf("gallop differs:\n plain %v\n gallop %v", plain, fast)
			}
			if stFast.Steps > stPlain.Steps {
				t.Fatalf("gallop took %d steps, two-pointer %d (short %d, long %d)",
					stFast.Steps, stPlain.Steps, len(short), len(long))
			}
		})
	})
	t.Run("any", func(t *testing.T) {
		rapid.Check(t, func(t *rapid.T) {
			child := segs(t, "child", rapid.IntRange(0, 60).Draw(t, "nc"))
			anc := segs(t, "anc", rapid.IntRange(0, 60).Draw(t, "na"))
			plain, _ := collect(child, anc, false)
			fast, _ := collect(child, anc, true)
			if !slices.Equal(plain, fast) {
				t.Fatalf("gallop differs:\n plain %v\n gallop %v", plain, fast)
			}
		})
	})
}

// TestGallopSteps pins the adversarial shape: 10 child segments against a
// parent of 100,000 at regular spacing.
func TestGallopSteps(t *testing.T) {
	var anc, child []Seg
	for i := range int64(100_000) {
		anc = append(anc, Seg{10 * i, 10*i + 10, uint32(1 + i%2)}) //nolint:gosec // small
	}
	for i := range int64(10) {
		child = append(child, Seg{100_000*i + 5_000, 100_000*i + 5_020, 4})
	}
	plain, stPlain := collect(child, anc, false)
	fast, stFast := collect(child, anc, true)
	if !slices.Equal(plain, fast) || len(fast) != 20 {
		t.Fatalf("conflicts: plain %d, gallop %d, want 20 equal", len(plain), len(fast))
	}
	t.Logf("steps: two-pointer %d, gallop %d", stPlain.Steps, stFast.Steps)
	if stFast.Steps*100 > stPlain.Steps {
		t.Fatalf("gallop %d steps, want under 1%% of two-pointer's %d", stFast.Steps, stPlain.Steps)
	}
}

type ann struct {
	p    string
	t    uint32
	set  uint32
	seen uint8
}

func build(t *testing.T, base, end int64, sets [][]uint32, anns ...ann) *index.Index {
	t.Helper()
	var cs []reduce.Change
	for _, a := range anns {
		cs = append(cs, reduce.Change{T: a.t, Prefix: netip.MustParsePrefix(a.p), Set: a.set, PeersSeen: a.seen})
	}
	slices.SortStableFunc(cs, func(a, b reduce.Change) int { return cmp.Compare(a.T, b.T) })
	ix, err := index.Build(base, end, cs, sets, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if err := ix.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	return ix
}

func idOf(t *testing.T, ix *index.Index, p string) int32 {
	t.Helper()
	want := netip.MustParsePrefix(p)
	for id := range ix.Prefixes {
		if ix.Prefix(uint32(id)) == want { //nolint:gosec // small
			return int32(id) //nolint:gosec // small
		}
	}
	t.Fatalf("%s not indexed", p)
	return -1
}

func TestDetectSmall(t *testing.T) {
	sets := [][]uint32{nil, {1}, {2}}
	ix := build(t, 0, 1000, sets,
		ann{"10.0.0.0/16", 0, 1, 17},
		ann{"10.0.5.0/24", 100, 2, 9},
		ann{"10.0.5.0/24", 200, 0, 0},
	)
	got, st, err := Detect(context.Background(), ix, 0, 1000, Options{})
	if err != nil {
		t.Fatal(err)
	}
	want := []Conflict{{
		Child: idOf(t, ix, "10.0.5.0/24"), Ancestor: idOf(t, ix, "10.0.0.0/16"),
		ChildSet: 2, AncSet: 1, Start: 100, End: 200, PeersSeen: 9, Addresses: 256,
	}}
	if !slices.Equal(got, want) {
		t.Fatalf("Detect = %+v, want %+v", got, want)
	}
	if st.Conflicts != 1 || st.Prefixes != 2 || st.Internal != 1 {
		t.Fatalf("stats %+v", st)
	}

	same := build(t, 0, 1000, sets,
		ann{"10.0.0.0/16", 0, 1, 17},
		ann{"10.0.5.0/24", 100, 1, 9},
		ann{"10.0.5.0/24", 200, 0, 0},
	)
	if got, _, err := Detect(context.Background(), same, 0, 1000, Options{}); err != nil || len(got) != 0 {
		t.Fatalf("same origin: %+v, %v; want none", got, err)
	}

	// Clipped to the scan window: the conflict is cut to [150, 200).
	got, _, err = Detect(context.Background(), ix, 150, 1000, Options{})
	if err != nil || len(got) != 1 || got[0].Start != 150 || got[0].End != 200 {
		t.Fatalf("window [150, 1000): %+v, %v", got, err)
	}
}

func TestDetectMergesAndNamesAncestor(t *testing.T) {
	sets := [][]uint32{nil, {1}, {2}, {3}}
	ix := build(t, 0, 1000, sets,
		ann{"10.0.0.0/8", 0, 1, 10},
		ann{"10.1.0.0/16", 0, 1, 10},
		ann{"10.1.0.0/16", 300, 0, 0}, // the /8 takes over with the same set
		ann{"10.1.1.0/24", 100, 2, 5},
		ann{"10.1.1.0/24", 500, 3, 6},
	)
	got, _, err := Detect(context.Background(), ix, 0, 1000, Options{})
	if err != nil {
		t.Fatal(err)
	}
	s8, s16, s24 := idOf(t, ix, "10.0.0.0/8"), idOf(t, ix, "10.1.0.0/16"), idOf(t, ix, "10.1.1.0/24")
	want := []Conflict{
		{Child: s24, Ancestor: s16, ChildSet: 2, AncSet: 1, Start: 100, End: 300, PeersSeen: 5, Addresses: 256},
		{Child: s24, Ancestor: s8, ChildSet: 2, AncSet: 1, Start: 300, End: 500, PeersSeen: 5, Addresses: 256},
		{Child: s24, Ancestor: s8, ChildSet: 3, AncSet: 1, Start: 500, End: 1000, PeersSeen: 6, Addresses: 256},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Detect =\n %+v\nwant\n %+v", got, want)
	}
}

func TestDetectTruncatesAndCancels(t *testing.T) {
	sets := [][]uint32{nil, {1}, {2}}
	anns := []ann{{"10.0.0.0/8", 0, 1, 1}}
	for i := range 5 {
		anns = append(anns, ann{netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(i), 0, 0}), 16).String(), 10, 2, 1}) //nolint:gosec // small
	}
	ix := build(t, 0, 100, sets, anns...)
	got, st, err := Detect(context.Background(), ix, 0, 100, Options{MaxConflicts: 3})
	if err != nil || len(got) != 3 || !st.Truncated || st.Conflicts != 3 {
		t.Fatalf("got %d, %+v, %v; want 3 truncated", len(got), st, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := Detect(ctx, ix, 0, 100, Options{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}

// TestDetectPeakStack: a /8 with two deep chains (/9 to /24 under each
// half). The stack holds only one chain at a time, so its peak equals the
// largest sum of effective-ancestor timelines along one root-to-leaf path,
// and is well under the sum over all prefixes with a child.
func TestDetectPeakStack(t *testing.T) {
	sets := [][]uint32{nil, {1}, {2}, {3}}
	var anns []ann
	for _, half := range []byte{0, 128} {
		for l := 9; l <= 24; l++ {
			p := netip.PrefixFrom(netip.AddrFrom4([4]byte{10, half, 0, 0}), l).String()
			for k := range uint32(4) {
				anns = append(anns, ann{p, uint32(l)*40 + k*7, 1 + (uint32(l)+k)%3, 3}) //nolint:gosec // small
			}
		}
	}
	anns = append(anns, ann{"10.0.0.0/8", 1, 1, 1}, ann{"10.0.0.0/8", 999, 0, 0})
	ix := build(t, 0, 2000, sets, anns...)

	n := len(ix.Prefixes)
	a := make([][]Seg, n)
	pathSum := make([]int, n)
	hasChild := make([]bool, n)
	for _, p := range ix.Parent {
		if p >= 0 {
			hasChild[p] = true
		}
	}
	maxPath, total := 0, 0
	for id := range n {
		var anc []Seg
		par := ix.Parent[id]
		if par >= 0 {
			anc, pathSum[id] = a[par], pathSum[par]
		}
		if hasChild[id] {
			a[id] = Overlay(Own(ix, int32(id), 0, 2000), anc) //nolint:gosec // small
			pathSum[id] += len(a[id])
			total += len(a[id])
		}
		maxPath = max(maxPath, pathSum[id])
	}
	for _, g := range []bool{false, true} {
		_, st, err := Detect(context.Background(), ix, 0, 2000, Options{NoGallop: !g})
		if err != nil {
			t.Fatal(err)
		}
		if st.PeakStackSegs != maxPath || st.PeakStackSegs*3 > total*2 {
			t.Fatalf("peak %d, deepest path %d, all prefixes %d", st.PeakStackSegs, maxPath, total)
		}
		t.Logf("peak stack %d segments; deepest path %d; all internal prefixes %d", st.PeakStackSegs, maxPath, total)
	}
}

// key is a conflict by prefixes instead of ids, for comparing with the brute
// force.
type key struct {
	child, anc netip.Prefix
	cs, as     uint32
	start, end int64
	peers      uint8
}

// brute is an obviously right detector over a Case: for every elementary
// interval between change times it finds, for each announced prefix, the
// longest announced prefix strictly covering it, and reports the interval
// when the child's set is not a subset. Touching intervals with the same
// (child, cover, sets) are merged.
func brute(c indextest.Case) []key {
	at := func(p netip.Prefix, t int64) (uint32, uint8) {
		var set uint32
		var peers uint8
		for _, ch := range c.Changes {
			if ch.Prefix == p && int64(ch.T) <= t && ch.Set != set { // a repeat keeps its first peers count
				set, peers = ch.Set, ch.PeersSeen
			}
		}
		return set, peers
	}
	times := []int64{c.Base, c.End}
	for _, ch := range c.Changes {
		times = append(times, int64(ch.T))
	}
	slices.Sort(times)
	times = slices.Compact(times)
	subset := func(a, b uint32) bool {
		for _, x := range c.Sets[a] {
			if !slices.Contains(c.Sets[b], x) {
				return false
			}
		}
		return true
	}
	var out []key
	for _, p := range c.Prefixes {
		var last *key
		for i := 0; i+1 < len(times); i++ {
			s, e := times[i], times[i+1]
			cs, peers := at(p, s)
			if cs == 0 {
				last = nil
				continue
			}
			var cover netip.Prefix
			var as uint32
			for _, q := range c.Prefixes {
				if q.Bits() < p.Bits() && q.Addr().BitLen() == p.Addr().BitLen() && q.Contains(p.Addr()) &&
					(!cover.IsValid() || q.Bits() > cover.Bits()) {
					if qs, _ := at(q, s); qs != 0 {
						cover, as = q, qs
					}
				}
			}
			if !cover.IsValid() || subset(cs, as) {
				last = nil
				continue
			}
			k := key{p, cover, cs, as, s, e, peers}
			if last != nil && last.child == k.child && last.anc == k.anc && last.cs == k.cs && last.as == k.as && last.end == s {
				last.end = e
				continue
			}
			out = append(out, k)
			last = &out[len(out)-1]
		}
	}
	return out
}

func sortKeys(ks []key) {
	slices.SortFunc(ks, func(a, b key) int {
		if c := a.child.Addr().Compare(b.child.Addr()); c != 0 {
			return c
		}
		if c := cmp.Compare(a.child.Bits(), b.child.Bits()); c != 0 {
			return c
		}
		return cmp.Compare(a.start, b.start)
	})
}

func TestProp_DetectEqualsBruteForce(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		c := indextest.Cases().Draw(t, "case")
		ix, err := index.Build(c.Base, c.End, c.Changes, c.Sets, nil)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		want := brute(c)
		sortKeys(want)
		for _, g := range []bool{false, true} {
			cs, st, err := Detect(context.Background(), ix, c.Base, c.End, Options{NoGallop: !g})
			if err != nil {
				t.Fatal(err)
			}
			got := make([]key, len(cs))
			for i, x := range cs {
				got[i] = key{ix.Prefix(uint32(x.Child)), ix.Prefix(uint32(x.Ancestor)), x.ChildSet, x.AncSet, x.Start, x.End, x.PeersSeen} //nolint:gosec // ids >= 0
				if i > 0 && (cs[i-1].Child > x.Child || cs[i-1].Child == x.Child && cs[i-1].Start >= x.Start) {
					t.Fatalf("output not ordered by (child, start) at %d", i)
				}
			}
			sortKeys(got)
			if !slices.Equal(got, want) {
				t.Fatalf("gallop=%v (%+v):\n got  %v\n want %v", g, st, got, want)
			}
		}
	})
}
