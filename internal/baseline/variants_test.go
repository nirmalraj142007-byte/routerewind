package baseline

import (
	"errors"
	"math"
	"net/netip"
	"slices"
	"testing"
	"unsafe"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// variant is what B0' and its two stronger forms have in common.
type variant interface {
	Lookup(ip netip.Addr, t int64) (oracle.Answer, error)
	Origins(set uint32) []uint32
}

var variants = []struct {
	name  string
	build func(base, end int64, changes []reduce.Change, sets [][]uint32) variant
}{
	{"B0-map32", func(b, e int64, c []reduce.Change, s [][]uint32) variant { return NewMap32(b, e, c, s) }},
	{"B0-trie", func(b, e int64, c []reduce.Change, s [][]uint32) variant { return NewTrie(b, e, c, s) }},
}

func TestProp_VariantsMatchOracle(t *testing.T) {
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			rapid.Check(t, func(rt *rapid.T) {
				c := indextest.Cases().Draw(rt, "case")
				qs := indextest.Queries(c).Draw(rt, "queries")
				s := v.build(c.Base, c.End, c.Changes, c.Sets)
				iv := oracle.FromChanges(c.End, c.Changes)
				for _, q := range qs {
					want := oracle.Lookup(iv, q)
					want.PeersSeen = 0 // baselines answer origins, not peers seen
					got, err := s.Lookup(q.IP, q.T)
					if err != nil {
						rt.Fatalf("%v: %v", q, err)
					}
					if got != want || !slices.Equal(s.Origins(got.Set), c.Sets[want.Set]) {
						rt.Fatalf("%v: %+v, oracle %+v", q, got, want)
					}
				}
			})
		})
	}
}

func TestVariantsPropertiesAndErrors(t *testing.T) {
	parent, child := netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("10.1.0.0/16")
	v6 := netip.MustParsePrefix("2001:db8::/32")
	const base, end = int64(1000), int64(2000)
	changes := []reduce.Change{
		{T: 1005, Prefix: netip.MustParsePrefix("192.0.2.0/24"), Set: 0}, // withdrawal only: dropped
		{T: 1010, Prefix: parent, Set: 1},
		{T: 1020, Prefix: child, Set: 2},
		{T: 1025, Prefix: v6, Set: 1},
		{T: 1030, Prefix: child, Set: 2}, // repeat: dropped
		{T: 1040, Prefix: child, Set: 0},
		{T: 1050, Prefix: child, Set: 3},
	}
	tls := timelines(base, end, changes)
	if len(tls) != 3 || tls[0].pfx != parent || tls[1].pfx != child || tls[2].pfx != v6 || len(tls[1].ev) != 3 {
		t.Fatalf("timelines: %+v", tls)
	}
	for _, tl := range tls {
		if cap(tl.ev) != len(tl.ev) {
			t.Errorf("%v: cap %d, len %d", tl.pfx, cap(tl.ev), len(tl.ev))
		}
	}
	if n := unsafe.Sizeof(trieNode{}); n != 32 {
		t.Errorf("a trie node is %d bytes, want 32", n)
	}

	ip := netip.MustParseAddr("10.1.2.3")
	for _, v := range variants {
		s := v.build(base, end, changes, indextest.Sets())
		for _, c := range []struct {
			ip   netip.Addr
			at   int64
			want netip.Prefix
		}{
			{ip, 1005, netip.Prefix{}},
			{ip, 1015, parent},
			{ip, 1035, child},
			{ip, 1045, parent}, // the child is withdrawn
			{ip, 1999, child},
			{netip.MustParseAddr("::ffff:10.1.2.3"), 1035, child},
			{netip.MustParseAddr("2001:db8::1%eth0"), 1025, v6},
			{netip.MustParseAddr("192.0.2.1"), 1500, netip.Prefix{}},
		} {
			got, err := s.Lookup(c.ip, c.at)
			if err != nil || got.Prefix != c.want || got.Found != c.want.IsValid() {
				t.Errorf("%s: %v at %d: %+v, %v; want %v", v.name, c.ip, c.at, got, err, c.want)
			}
		}
		if n := testing.AllocsPerRun(100, func() { _, _ = s.Lookup(ip, 1045) }); n != 0 {
			t.Errorf("%s: %v allocations per lookup, want 0", v.name, n)
		}
		for _, at := range []int64{math.MinInt64, base - 1, end, end + 10} {
			if _, err := s.Lookup(ip, at); !errors.Is(err, index.ErrOutsideWindow) {
				t.Errorf("%s: Lookup(%d) err = %v, want ErrOutsideWindow", v.name, at, err)
			}
		}
		if _, err := s.Lookup(netip.Addr{}, base); !errors.Is(err, index.ErrInvalidAddr) {
			t.Errorf("%s: Lookup(invalid) err = %v, want ErrInvalidAddr", v.name, err)
		}
	}
}
