package index

import (
	"errors"
	"flag"
	"math"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// TestMain makes 1,000 cases the default of the property tests here; a
// -rapid.checks on the command line, parsed later, still wins.
func TestMain(m *testing.M) {
	if err := flag.Set("rapid.checks", "1000"); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

func pfx(s string) netip.Prefix { return netip.MustParsePrefix(s) }

const base, end = 1000, 2000

var (
	testSets = indextest.Sets()
	parent   = pfx("10.0.0.0/8")
	child    = pfx("10.1.0.0/16")
)

// twoNested: the parent is announced from 1010 on; the child from 1020 to
// 1040 and again from 1050 on, with a repeat at 1030 that changes nothing.
func twoNested() []reduce.Change {
	return []reduce.Change{
		{T: 1010, Prefix: child, Set: 0}, // withdrawal of what was never announced
		{T: 1010, Prefix: parent, Set: 1},
		{T: 1020, Prefix: child, Set: 2},
		{T: 1030, Prefix: child, Set: 2},
		{T: 1040, Prefix: child, Set: 0},
		{T: 1045, Prefix: parent, Set: 3},
		{T: 1050, Prefix: child, Set: 1},
	}
}

func mustBuild(t testing.TB, base, end int64, changes []reduce.Change, sets [][]uint32) *Index {
	t.Helper()
	ix, err := Build(base, end, changes, sets, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ix
}

func TestEventIsEightBytes(t *testing.T) {
	if got := unsafe.Sizeof(Event{}); got != 8 {
		t.Fatalf("Event is %d bytes, want 8", got)
	}
}

func TestBuildTwoNested(t *testing.T) {
	ix := mustBuild(t, base, end, twoNested(), testSets)
	if want := []uint32{0, 2, 5}; !slices.Equal(ix.Off, want) {
		t.Errorf("Off = %v, want %v", ix.Off, want)
	}
	if want := []Event{{10, 1}, {45, 3}, {20, 2}, {40, 0}, {50, 1}}; !slices.Equal(ix.Ev, want) {
		t.Errorf("Ev = %v, want %v", ix.Ev, want)
	}
	if want := []uint32{0, 0, 1, 2, 4, 7}; !slices.Equal(ix.SetOff, want) {
		t.Errorf("SetOff = %v, want %v", ix.SetOff, want)
	}
	if want := []uint32{64496, 64497, 64496, 64497, 64497, 64498, 4200000000}; !slices.Equal(ix.ASNs, want) {
		t.Errorf("ASNs = %v, want %v", ix.ASNs, want)
	}
	for id, want := range []netip.Prefix{parent, child} {
		if got := ix.Prefix(uint32(id)); got != want {
			t.Errorf("Prefix(%d) = %v, want %v", id, got, want)
		}
		if got, ok := ix.LPM.Get(want); !ok || got != uint32(id) {
			t.Errorf("LPM.Get(%v) = %d, %v, want %d", want, got, ok, id)
		}
	}
}

func TestLookup(t *testing.T) {
	ix := mustBuild(t, base, end, twoNested(), testSets)
	in := netip.MustParseAddr("10.1.2.3")
	for _, tc := range []struct {
		name         string
		ip           netip.Addr
		t            int64
		prefix       netip.Prefix // zero: not found
		origins      []uint32
		since, until int64
	}{
		{"child announced", in, 1035, child, []uint32{64497}, 1020, 1040},
		{"child withdrawn, parent answers", in, 1042, parent, []uint32{64496}, 1010, 1045},
		{"child not seen yet, parent answers", in, 1019, parent, []uint32{64496}, 1010, 1045},
		{"outside the child", netip.MustParseAddr("10.2.0.0"), 1030, parent, []uint32{64496}, 1010, 1045},
		{"before the first event", in, 1009, netip.Prefix{}, nil, 0, 0},
		{"at the window's start", in, base, netip.Prefix{}, nil, 0, 0},
		{"not covered", netip.MustParseAddr("11.0.0.1"), 1030, netip.Prefix{}, nil, 0, 0},
		{"other family", netip.MustParseAddr("a01::"), 1030, netip.Prefix{}, nil, 0, 0},
		{"t == event time", in, 1020, child, []uint32{64497}, 1020, 1040},
		{"t == withdrawal time", in, 1040, parent, []uint32{64496}, 1010, 1045},
		{"two origins", in, 1045, parent, []uint32{64496, 64497}, 1045, end},
		{"last event, until the window's end", in, end - 1, child, []uint32{64496}, 1050, end},
		{"IPv4-mapped", netip.MustParseAddr("::ffff:10.1.2.3"), 1035, child, []uint32{64497}, 1020, 1040},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := ix.Lookup(tc.ip, tc.t)
			if err != nil {
				t.Fatal(err)
			}
			if r.Found != tc.prefix.IsValid() || r.Prefix != tc.prefix || !slices.Equal(r.Origins, tc.origins) ||
				r.Since != tc.since || r.Until != tc.until || r.Gap {
				t.Errorf("got %+v", r)
			}
		})
	}
}

func TestLookupErrors(t *testing.T) {
	ix := mustBuild(t, base, end, twoNested(), testSets)
	ip := netip.MustParseAddr("10.1.2.3")
	for _, at := range []int64{math.MinInt64, -1, base - 1, end, end + 1<<32, math.MaxInt64} {
		if r, err := ix.Lookup(ip, at); !errors.Is(err, ErrOutsideWindow) || r.Found {
			t.Errorf("Lookup at %d: %+v, %v, want ErrOutsideWindow", at, r, err)
		}
	}
	if _, err := ix.Lookup(netip.Addr{}, base); !errors.Is(err, ErrInvalidAddr) {
		t.Errorf("Lookup of the zero Addr: %v, want ErrInvalidAddr", err)
	}
}

func TestLookupZoneIgnored(t *testing.T) {
	p := pfx("fe80::/10")
	ix := mustBuild(t, base, end, []reduce.Change{{T: base, Prefix: p, Set: 1}}, testSets)
	if r, err := ix.Lookup(netip.MustParseAddr("fe80::1%eth0"), base); err != nil || r.Prefix != p {
		t.Errorf("got %+v, %v", r, err)
	}
}

func TestBuildEmpty(t *testing.T) {
	ix := mustBuild(t, base, end, nil, [][]uint32{nil})
	if r, err := ix.Lookup(netip.MustParseAddr("10.0.0.1"), base); err != nil || r.Found {
		t.Errorf("got %+v, %v", r, err)
	}
}

// Every family and length survives the Lens encoding, and ids come out in
// (family, address, length) order whatever the order of the changes.
func TestPrefixEncoding(t *testing.T) {
	var want []netip.Prefix
	for _, a := range []string{"0.0.0.0", "255.255.255.255", "::", "ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"} {
		ip := netip.MustParseAddr(a)
		for bits := 0; bits <= ip.BitLen(); bits++ {
			if p := netip.PrefixFrom(ip, bits).Masked(); !slices.Contains(want, p) {
				want = append(want, p)
			}
		}
	}
	changes := make([]reduce.Change, 0, len(want))
	for _, p := range slices.Backward(want) {
		changes = append(changes, reduce.Change{T: base, Prefix: p, Set: 1})
	}
	ix := mustBuild(t, base, end, changes, testSets)
	if len(ix.Prefixes) != len(want) {
		t.Fatalf("%d prefixes, want %d", len(ix.Prefixes), len(want))
	}
	for id, w := range want {
		got := ix.Prefix(uint32(id))
		if got != w {
			t.Errorf("id %d is %v, want %v", id, got, w)
		}
		if fam := ix.Lens[id]&lenV6 != 0; fam != w.Addr().Is6() && w != netip.PrefixFrom(w.Addr(), 128) {
			t.Errorf("%v: family bit %v", w, fam)
		}
	}
}

func TestBuildErrors(t *testing.T) {
	ok := reduce.Change{T: 1010, Prefix: parent, Set: 1}
	with := func(f func(*reduce.Change)) []reduce.Change {
		c := ok
		f(&c)
		return []reduce.Change{ok, c}
	}
	for _, tc := range []struct {
		name      string
		base, end int64
		changes   []reduce.Change
		sets      [][]uint32
		want      string
	}{
		{"times go backwards", base, end, with(func(c *reduce.Change) { c.T = 1009; c.Set = 2 }), testSets, "after its change at"},
		{"times go backwards, repeated set", base, end, with(func(c *reduce.Change) { c.T = 1009 }), testSets, "after its change at"},
		{"same second", base, end, with(func(c *reduce.Change) { c.Set = 2 }), testSets, "after its change at"},
		{"before the window", base, end, with(func(c *reduce.Change) { c.T = base - 1; c.Prefix = child }), testSets, "outside the window"},
		{"after the window", base, end, with(func(c *reduce.Change) { c.T = end }), testSets, "outside the window"},
		{"unknown set", base, end, with(func(c *reduce.Change) { c.T = 1020; c.Set = 5 }), testSets, "set 5 of 5"},
		{"host bits", base, end, with(func(c *reduce.Change) { c.Prefix = pfx("10.1.0.0/8") }), testSets, "not canonical"},
		{"invalid prefix", base, end, with(func(c *reduce.Change) { c.Prefix = netip.Prefix{} }), testSets, "not canonical"},
		{"empty window", base, base, nil, testSets, "bad window"},
		{"window too long", 0, math.MaxUint32 + 1, nil, testSets, "bad window"},
		{"no sets", base, end, nil, nil, "set 0"},
		{"set 0 not empty", base, end, nil, [][]uint32{{1}}, "set 0"},
		{"another empty set", base, end, nil, [][]uint32{nil, {}}, "set 1 is empty"},
		{"unsorted set", base, end, nil, [][]uint32{nil, {2, 1}}, "not sorted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Build(tc.base, tc.end, tc.changes, tc.sets, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestBuildDeterministic(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		c := indextest.Cases().Draw(rt, "case")
		a, err := Build(c.Base, c.End, c.Changes, c.Sets, nil)
		if err != nil {
			rt.Fatal(err)
		}
		b, err := Build(c.Base, c.End, c.Changes, c.Sets, nil)
		if err != nil {
			rt.Fatal(err)
		}
		if a.SHA256() != b.SHA256() {
			rt.Fatal("two builds of the same input differ")
		}
	})
}

// The hash covers every array, so it can tell two indexes apart.
func TestSHA256CoversEveryArray(t *testing.T) {
	want := mustBuild(t, base, end, twoNested(), testSets).SHA256()
	for name, mutate := range map[string]func(*Index){
		"Base":      func(ix *Index) { ix.Base++ },
		"End":       func(ix *Index) { ix.End++ },
		"Prefixes":  func(ix *Index) { ix.Prefixes[1][15]++ },
		"Lens":      func(ix *Index) { ix.Lens[1]++ },
		"Off":       func(ix *Index) { ix.Off[1]++ },
		"Ev.T":      func(ix *Index) { ix.Ev[4].T++ },
		"Ev.Set":    func(ix *Index) { ix.Ev[0].Set++ },
		"PeersSeen": func(ix *Index) { ix.PeersSeen[2]++ },
		"SetOff":    func(ix *Index) { ix.SetOff[2]++ },
		"ASNs":      func(ix *Index) { ix.ASNs[6]++ },
		"Gaps":      func(ix *Index) { ix.Gaps = []Interval{{1, 2}} },
	} {
		ix := mustBuild(t, base, end, twoNested(), testSets)
		mutate(ix)
		if ix.SHA256() == want {
			t.Errorf("%s is not hashed", name)
		}
	}
}

// Tiny synthetic index: the two nested prefixes. Lookup makes 0 allocations
// (also asserted by TestLookupAllocs). The benchmark over real data is in bench/.
func BenchmarkLookup(b *testing.B) {
	ix := mustBuild(b, base, end, twoNested(), testSets)
	for _, bc := range []struct {
		name string
		t    int64
	}{{"hit=child", 1035}, {"hit=parent", 1042}, {"miss", 1005}} {
		b.Run("size=tiny/"+bc.name, func(b *testing.B) {
			ip := netip.MustParseAddr("10.1.2.3")
			b.ReportAllocs()
			for b.Loop() {
				if _, err := ix.Lookup(ip, bc.t); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
