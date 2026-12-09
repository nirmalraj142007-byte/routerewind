package index

import (
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// testGaps are two coverage gaps of the window [base, end), in Unix seconds.
var testGaps = []Interval{{Start: 1100, End: 1200}, {Start: 1500, End: 1600}}

// validSmall is twoNested with PeersSeen and two gaps. Its layout:
// prefix 0 is 10.0.0.0/8 with events Ev[0:2] (1010 set 1, 1045 set 3);
// prefix 1 is 10.1.0.0/16, Parent 0, with Ev[2:5] (1020 set 2, 1040 set 0,
// 1050 set 1).
func validSmall(t testing.TB) *Index {
	t.Helper()
	changes := twoNested()
	for i := range changes {
		if changes[i].Set != 0 {
			changes[i].PeersSeen = uint8(3 + i) //nolint:gosec // small
		}
	}
	ix, err := Build(base, end, changes, testSets, testGaps)
	if err != nil {
		t.Fatal(err)
	}
	return ix
}

// clone copies every array of ix, so a test can damage one.
func clone(ix *Index) *Index {
	c := *ix
	c.Prefixes = slices.Clone(ix.Prefixes)
	c.Lens = slices.Clone(ix.Lens)
	c.Parent = slices.Clone(ix.Parent)
	c.Off = slices.Clone(ix.Off)
	c.Ev = slices.Clone(ix.Ev)
	c.PeersSeen = slices.Clone(ix.PeersSeen)
	c.SetOff = slices.Clone(ix.SetOff)
	c.ASNs = slices.Clone(ix.ASNs)
	c.Gaps = slices.Clone(ix.Gaps)
	return &c
}

func TestValidateAcceptsBuilt(t *testing.T) {
	ix := validSmall(t)
	if err := ix.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(ix.Ev) != 5 || ix.Off[1] != 2 || ix.Parent[1] != 0 {
		t.Fatalf("layout changed: %d events, off %v, parent %v", len(ix.Ev), ix.Off, ix.Parent)
	}
	if err := mustBuild(t, base, end, nil, [][]uint32{nil}).Validate(); err != nil {
		t.Errorf("empty index: %v", err)
	}
}

// Each case breaks one invariant of a valid index; Validate names it.
func TestValidateRejects(t *testing.T) {
	for _, tc := range []struct {
		inv    string
		damage func(*Index)
	}{
		{InvWindow, func(ix *Index) { ix.End = ix.Base }},
		{InvLengths, func(ix *Index) { ix.Parent = ix.Parent[:1] }},
		{InvOff, func(ix *Index) { ix.Off[1] = 4; ix.Off[2] = 3 }},
		{InvOff, func(ix *Index) { ix.Off[2] = 4 }},
		{InvTimeOrder, func(ix *Index) { ix.Ev[3].T = ix.Ev[2].T }},
		{InvEventEnd, func(ix *Index) { ix.Ev[1].T = end - base }},
		{InvAdjacent, func(ix *Index) { ix.Ev[3].Set = ix.Ev[2].Set }},
		{InvAdjacent, func(ix *Index) { ix.Ev[0].Set = 0 }},                      // withdrawn before the first event already
		{InvSetRange, func(ix *Index) { ix.Ev[0].Set = uint32(len(ix.SetOff)) }}, //nolint:gosec // small
		{InvSetRange, func(ix *Index) { ix.Ev[0].Set = 1<<32 - 1 }},
		{InvSetOff, func(ix *Index) { ix.SetOff[len(ix.SetOff)-1]-- }},
		{InvSetZero, func(ix *Index) { ix.SetOff[1] = 1 }},
		{InvSetASNs, func(ix *Index) { s := ix.SetOff[4]; ix.ASNs[s], ix.ASNs[s+1] = ix.ASNs[s+1], ix.ASNs[s] }},
		{InvLens, func(ix *Index) { ix.Lens[0] = 33 }},
		{InvCanonical, func(ix *Index) { ix.Prefixes[1][3] = 1 }},
		{InvCanonical, func(ix *Index) { ix.Prefixes[0][4] = 1 }}, // past an IPv4 address
		{InvPrefixSort, func(ix *Index) {
			ix.Prefixes[0], ix.Prefixes[1] = ix.Prefixes[1], ix.Prefixes[0]
			ix.Lens[0], ix.Lens[1] = ix.Lens[1], ix.Lens[0]
		}},
		{InvPrefixSort, func(ix *Index) { ix.Prefixes[1], ix.Lens[1] = ix.Prefixes[0], ix.Lens[0] }}, // a duplicate
		{InvParent, func(ix *Index) { ix.Parent[1] = -1 }},
		{InvParent, func(ix *Index) { ix.Parent[0] = 1 }},
		{InvGaps, func(ix *Index) { ix.Gaps[1].Start = ix.Gaps[0].End - 1 }},
		{InvGaps, func(ix *Index) { ix.Gaps[0].End = ix.Gaps[0].Start }},
		{InvGaps, func(ix *Index) { ix.Gaps[1].End = end - base + 1 }},
		{InvPeersSeen, func(ix *Index) { ix.PeersSeen = ix.PeersSeen[:len(ix.PeersSeen)-1] }},
	} {
		t.Run(tc.inv, func(t *testing.T) {
			ix := clone(validSmall(t))
			tc.damage(ix)
			err := ix.Validate()
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("Validate = %v, want ErrInvalid", err)
			}
			if !strings.HasPrefix(err.Error(), ErrInvalid.Error()+": "+tc.inv+": ") {
				t.Errorf("Validate = %q, want it to name %q", err, tc.inv)
			}
		})
	}
}

// A deeper forest: the nearest cover, not just any cover, is the parent.
func TestValidateNearestParent(t *testing.T) {
	ix := mustBuild(t, base, end, []reduce.Change{
		{T: 1001, Prefix: pfx("10.0.0.0/8"), Set: 1},
		{T: 1001, Prefix: pfx("10.1.0.0/16"), Set: 1},
		{T: 1001, Prefix: pfx("10.1.2.0/24"), Set: 1},
	}, testSets)
	if err := ix.Validate(); err != nil {
		t.Fatal(err)
	}
	ix.Parent[2] = 0 // covers it, but 10.1.0.0/16 lies between
	if err := ix.Validate(); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "nearest") {
		t.Errorf("Validate = %v, want the nearest cover named", err)
	}
}

// Validate never panics, whatever one element of one array holds.
func TestProp_ValidateNeverPanics(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		c := indextest.Cases().Draw(rt, "case")
		ix, err := Build(c.Base, c.End, c.Changes, c.Sets, nil)
		if err != nil {
			rt.Fatal(err)
		}
		if err := ix.Validate(); err != nil {
			rt.Fatal(err)
		}
		ix = clone(ix)
		v := rapid.Uint32().Draw(rt, "value")
		pick := func(n int) int { return rapid.IntRange(0, n-1).Draw(rt, "at") }
		if len(ix.Prefixes) == 0 {
			ix.Gaps = append(ix.Gaps, Interval{Start: v, End: v >> 1})
			_ = ix.Validate()
			return
		}
		switch rapid.IntRange(0, 6).Draw(rt, "array") {
		case 0:
			ix.Off[pick(len(ix.Off))] = v
		case 1:
			ix.SetOff[pick(len(ix.SetOff))] = v
		case 2:
			if len(ix.Ev) > 0 {
				ix.Ev[pick(len(ix.Ev))] = Event{T: v, Set: v >> 3}
			}
		case 3:
			ix.Lens[pick(len(ix.Lens))] = uint8(v) //nolint:gosec // any byte
		case 4:
			ix.Parent[pick(len(ix.Parent))] = int32(v) //nolint:gosec // any value
		case 5:
			ix.Prefixes[pick(len(ix.Prefixes))][pick(16)] = uint8(v) //nolint:gosec // any byte
		case 6:
			ix.Gaps = append(ix.Gaps, Interval{Start: v, End: v >> 1})
		}
		_ = ix.Validate()
	})
}

func TestLookupGap(t *testing.T) {
	ix := validSmall(t)
	for _, q := range []struct {
		ip    string
		t     int64
		found bool
		gap   bool
	}{
		{"10.1.2.3", 1099, true, false},
		{"10.1.2.3", 1100, true, true},
		{"10.1.2.3", 1199, true, true},
		{"10.1.2.3", 1200, true, false},
		{"10.2.0.1", 1550, true, true},
		{"11.0.0.1", 1550, false, true}, // a miss in a gap says so too
		{"11.0.0.1", 1450, false, false},
		{"10.1.2.3", 1005, false, false},
	} {
		r, err := ix.Lookup(netip.MustParseAddr(q.ip), q.t)
		if err != nil {
			t.Fatal(err)
		}
		if r.Found != q.found || r.Gap != q.gap {
			t.Errorf("%s at %d: found %v gap %v, want %v %v", q.ip, q.t, r.Found, r.Gap, q.found, q.gap)
		}
	}
}

func TestLookupPeersSeen(t *testing.T) {
	ix := validSmall(t)
	// twoNested: the child's set 2 at 1020 is change 2, so 5 peers; the
	// repeat at 1030 (change 3) does not replace it. The parent at 1042 is
	// change 1: 4 peers.
	for _, q := range []struct {
		t    int64
		want uint8
	}{{1025, 5}, {1035, 5}, {1042, 4}, {1060, 9}} {
		r, err := ix.Lookup(netip.MustParseAddr("10.1.2.3"), q.t)
		if err != nil || !r.Found {
			t.Fatalf("at %d: %+v, %v", q.t, r, err)
		}
		if r.PeersSeen != q.want {
			t.Errorf("at %d: peers seen %d, want %d", q.t, r.PeersSeen, q.want)
		}
	}
}

// Build normalises gaps: clipped to the window, sorted, overlapping and
// touching ones joined. Lookup's Gap is "t is inside one of the input gaps".
func TestProp_Gaps(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		const b, e = int64(1_700_000_000), int64(1_700_000_100)
		var in []Interval
		for range rapid.IntRange(0, 8).Draw(rt, "gaps") {
			s := rapid.Int64Range(b-20, e+20).Draw(rt, "start")
			n := rapid.Int64Range(0, 30).Draw(rt, "len")
			in = append(in, Interval{Start: uint32(s), End: uint32(s + n)}) //nolint:gosec // 2023
		}
		ix, err := Build(b, e, nil, testSets, in)
		if err != nil {
			rt.Fatal(err)
		}
		if err := ix.Validate(); err != nil {
			rt.Fatal(err)
		}
		for i := 1; i < len(ix.Gaps); i++ {
			if ix.Gaps[i].Start <= ix.Gaps[i-1].End {
				rt.Fatalf("gaps %v touch", ix.Gaps)
			}
		}
		for at := b; at < e; at++ {
			want := slices.ContainsFunc(in, func(g Interval) bool { return int64(g.Start) <= at && at < int64(g.End) })
			r, err := ix.Lookup(netip.MustParseAddr("192.0.2.1"), at)
			if err != nil {
				rt.Fatal(err)
			}
			if r.Gap != want {
				rt.Fatalf("at %d: gap %v, want %v (input %v, index %v)", at, r.Gap, want, in, ix.Gaps)
			}
		}
	})
}

// Gaps split across a merge give the gaps of one build: Merge joins old's,
// which end at the old window's end, with the new ones that start there.
func TestMergeJoinsGaps(t *testing.T) {
	old, err := Build(1000, 1500, nil, testSets, []Interval{{1100, 1200}, {1400, 1500}})
	if err != nil {
		t.Fatal(err)
	}
	merged, err := Merge(old, nil, testSets, []Interval{{1500, 1550}, {1800, 1900}}, 1150, 2000)
	if err != nil {
		t.Fatal(err)
	}
	direct, err := Build(1150, 2000, nil, testSets, []Interval{{1100, 1200}, {1400, 1550}, {1800, 1900}})
	if err != nil {
		t.Fatal(err)
	}
	want := []Interval{{0, 50}, {250, 400}, {650, 750}}
	if !slices.Equal(merged.Gaps, want) || merged.SHA256() != direct.SHA256() {
		t.Errorf("merged gaps %v, direct %v, want %v", merged.Gaps, direct.Gaps, want)
	}
}
