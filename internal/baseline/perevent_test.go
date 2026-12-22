package baseline

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"slices"
	"testing"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/metrics"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

func TestProp_PerEventMatchesOracle(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		c := indextest.Cases().Draw(rt, "case")
		qs := indextest.Queries(c).Draw(rt, "queries")
		iv := oracle.FromChanges(c.End, c.Changes)

		pe, err := NewPerEvent(c.Base, c.End, c.Changes, c.Sets, -1)
		if err != nil {
			rt.Fatal(err)
		}
		for i := 1; i < len(pe.times); i++ {
			if pe.times[i] <= pe.times[i-1] {
				rt.Fatalf("version %d at %d after one at %d can never be selected", i, pe.times[i], pe.times[i-1])
			}
		}
		for _, q := range qs {
			want := oracle.Lookup(iv, q)
			want.PeersSeen = 0 // baselines answer origins, not peers seen
			got, err := pe.Lookup(q.IP, q.T)
			if err != nil {
				rt.Fatalf("%v: %v", q, err)
			}
			if got != want {
				rt.Fatalf("%v: PerEvent %+v, oracle %+v", q, got, want)
			}
			if !slices.Equal(pe.Origins(got.Set), c.Sets[got.Set]) {
				rt.Fatalf("%v: origins %v, want %v", q, pe.Origins(got.Set), c.Sets[got.Set])
			}
		}
	})
}

// guardCase is a baseline of n prefixes at base, then m single changes, one
// per second.
func guardCase(n, m int) (base, end int64, changes []reduce.Change) {
	base, end = 1_000_000, 1_000_000+int64(m)+10
	pfx := func(i int) netip.Prefix {
		var a [4]byte
		binary.BigEndian.PutUint32(a[:], 10<<24|uint32(i)) //nolint:gosec // i < 2^24
		return netip.PrefixFrom(netip.AddrFrom4(a), 32)
	}
	for i := range n {
		changes = append(changes, reduce.Change{T: uint32(base), Prefix: pfx(i), Set: 1}) //nolint:gosec // small
	}
	for j := range m {
		changes = append(changes, reduce.Change{T: uint32(base + 1 + int64(j)), Prefix: pfx(j % n), Set: uint32(2 + (j/n)%2)}) //nolint:gosec // small
	}
	return base, end, changes
}

func TestPerEventGuardRefuses(t *testing.T) {
	base, end, changes := guardCase(50_000, 30_000)
	_, err := NewPerEvent(base, end, changes, indextest.Sets(), 1<<20) // 1 MiB
	var ob *OverBudgetError
	if !errors.Is(err, ErrOverBudget) || !errors.As(err, &ob) {
		t.Fatalf("err = %v, want ErrOverBudget", err)
	}
	if ob.Projected <= ob.Budget || ob.Sampled != GuardSample || ob.Events != 80_000 {
		t.Errorf("projection %+v", ob)
	}
	t.Log(err)
}

func TestCheckpointGuard(t *testing.T) {
	base, end, changes := guardCase(50_000, 30_000)
	const k = 500
	_, err := NewCheckpointBudget(base, end, changes, indextest.Sets(), k, 1<<20) // 1 MiB
	var ob *OverBudgetError
	if !errors.Is(err, ErrOverBudget) || !errors.As(err, &ob) {
		t.Fatalf("err = %v, want ErrOverBudget", err)
	}
	if ob.Struct != "B2b k=500" || ob.Projected <= ob.Budget || ob.Sampled != GuardSample || ob.Events != 80_000 {
		t.Errorf("projection %+v", ob)
	}
	// The projection is close to what the whole build retains.
	c, n, err := metrics.MeasureBytes(func() *Checkpoint { return NewCheckpoint(base, end, changes, indextest.Sets(), k) })
	if err != nil {
		t.Fatal(err)
	}
	if r := float64(ob.Projected) / float64(n); r < 0.5 || r > 2 {
		t.Errorf("projected %d bytes, the build retains %d", ob.Projected, n)
	}
	// Admitted, and with a sample longer than the log, it is the same structure.
	for _, tc := range []struct {
		k      int
		budget int64
	}{{k, 1 << 40}, {100_000, 1 << 20}} {
		g, err := NewCheckpointBudget(base, end, changes, indextest.Sets(), tc.k, tc.budget)
		if err != nil {
			t.Fatalf("k=%d: %v", tc.k, err)
		}
		for i := range 200 {
			ip, at := changes[i*7].Prefix.Addr(), base+int64(i*149)
			got, _ := g.Lookup(ip, at)
			if want, _ := c.Lookup(ip, at); got != want {
				t.Fatalf("k=%d %v at %d: %+v, want %+v", tc.k, ip, at, got, want)
			}
		}
	}
}

func TestPerEventGuardAdmits(t *testing.T) {
	base, end, changes := guardCase(1_000, 12_000)
	pe, err := NewPerEvent(base, end, changes, indextest.Sets(), 1<<40)
	if err != nil {
		t.Fatal(err)
	}
	if pe.Versions() != 12_001 {
		t.Errorf("%d versions, want 12001", pe.Versions())
	}
	iv := oracle.FromChanges(end, changes)
	for _, q := range []oracle.Query{
		{IP: netip.MustParseAddr("10.0.0.5"), T: base},
		{IP: netip.MustParseAddr("10.0.0.5"), T: base + 6},
		{IP: netip.MustParseAddr("10.0.0.5"), T: end - 1},
		{IP: netip.MustParseAddr("10.0.3.231"), T: base + 1000},
		{IP: netip.MustParseAddr("192.0.2.1"), T: base + 5},
	} {
		got, err := pe.Lookup(q.IP, q.T)
		if err != nil {
			t.Fatal(err)
		}
		if want := noPeers(oracle.Lookup(iv, q)); got != want {
			t.Errorf("%v: PerEvent %+v, oracle %+v", q, got, want)
		}
	}
	if _, err := pe.Lookup(netip.MustParseAddr("10.0.0.1"), end); !errors.Is(err, index.ErrOutsideWindow) {
		t.Errorf("err = %v, want ErrOutsideWindow", err)
	}
	if _, err := pe.Lookup(netip.Addr{}, base); !errors.Is(err, index.ErrInvalidAddr) {
		t.Errorf("err = %v, want ErrInvalidAddr", err)
	}
}
