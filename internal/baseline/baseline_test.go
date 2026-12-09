package baseline

import (
	"errors"
	"flag"
	"math"
	"net/netip"
	"os"
	"testing"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

func TestMain(m *testing.M) {
	if err := flag.Set("rapid.checks", "1000"); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

func TestProp_MapSlicesMatchesOracle(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		c := indextest.Cases().Draw(rt, "case")
		qs := indextest.Queries(c).Draw(rt, "queries")

		ms := NewMapSlices(c.Base, c.End, c.Changes, c.Sets)
		iv := oracle.FromChanges(c.End, c.Changes)
		for _, q := range qs {
			want := oracle.Lookup(iv, q)
			want.PeersSeen = 0 // baselines answer origins, not peers seen
			got, err := ms.Lookup(q.IP, q.T)
			if err != nil {
				rt.Fatalf("%v: %v", q, err)
			}
			if got != want {
				rt.Fatalf("%v: MapSlices %+v, oracle %+v", q, got, want)
			}
		}
	})
}

func TestProp_CheckpointMatchesOracle(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		c := indextest.Cases().Draw(rt, "case")
		qs := indextest.Queries(c).Draw(rt, "queries")
		iv := oracle.FromChanges(c.End, c.Changes)

		for _, k := range []int{1, 7, 64} {
			cp := NewCheckpoint(c.Base, c.End, c.Changes, c.Sets, k)
			checkPoints(rt, cp)
			for _, q := range qs {
				want := oracle.Lookup(iv, q)
				want.PeersSeen = 0 // baselines answer origins, not peers seen
				got, err := cp.Lookup(q.IP, q.T)
				if err != nil {
					rt.Fatalf("k=%d %v: %v", k, q, err)
				}
				if got != want {
					rt.Fatalf("k=%d %v: Checkpoint %+v, oracle %+v", k, q, got, want)
				}
			}
		}
	})

	t.Run("k=1000_larger", func(t *testing.T) {
		rapid.Check(t, func(rt *rapid.T) {
			const base, end = int64(1_700_000_000), int64(1_700_100_000)
			prefixes := indextest.Prefixes().Draw(rt, "prefixes")
			// Expand to > 2,000 changes so k=1000 produces multiple checkpoints and non-trivial replay.
			nChanges := rapid.IntRange(2100, 2600).Draw(rt, "nChanges")
			changes := make([]reduce.Change, 0, nChanges)
			lastT := make(map[netip.Prefix]int64, len(prefixes))
			now := base
			for len(changes) < nChanges {
				now += rapid.Int64Range(0, 30).Draw(rt, "dt")
				if now >= end {
					break
				}
				p := rapid.SampledFrom(prefixes).Draw(rt, "p")
				if prev, ok := lastT[p]; ok && prev >= now {
					now = prev + 1
					if now >= end {
						break
					}
				}
				lastT[p] = now
				changes = append(changes, reduce.Change{
					T:      uint32(now), //nolint:gosec // test window fits uint32
					Prefix: p,
					Set:    uint32(rapid.IntRange(0, 4).Draw(rt, "set")), //nolint:gosec // small
				})
			}

			cp := NewCheckpoint(base, end, changes, indextest.Sets(), 1000)
			checkPoints(rt, cp)
			iv := oracle.FromChanges(end, changes)
			qs := indextest.Queries(indextest.Case{
				Base: base, End: end, Prefixes: prefixes, Changes: changes,
			}).Draw(rt, "queries")
			for _, q := range qs {
				want := oracle.Lookup(iv, q)
				want.PeersSeen = 0 // baselines answer origins, not peers seen
				got, err := cp.Lookup(q.IP, q.T)
				if err != nil {
					rt.Fatalf("k=1000 %v: %v", q, err)
				}
				if got != want {
					rt.Fatalf("k=1000 %v: Checkpoint %+v, oracle %+v", q, got, want)
				}
			}
		})
	})
}

// checkPoints fails unless every checkpoint can be selected by some time:
// times strictly increase, and the first is at base.
func checkPoints(t interface{ Fatalf(string, ...any) }, cp *Checkpoint) {
	if len(cp.points) == 0 || cp.points[0].t != 0 {
		t.Fatalf("no checkpoint at base: %+v", cp.points)
	}
	for i := 1; i < len(cp.points); i++ {
		if cp.points[i].t <= cp.points[i-1].t {
			t.Fatalf("checkpoint %d at %d after one at %d can never be selected", i, cp.points[i].t, cp.points[i-1].t)
		}
	}
}

func TestCheckpointDropsDeadPoints(t *testing.T) {
	const base, end = 1000, 2000
	var changes []reduce.Change
	for i := range 5 { // five prefixes announced at base, as a table dump is
		changes = append(changes, reduce.Change{T: base, Prefix: netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(i), 0, 0}), 16), Set: 1})
	}
	changes = append(changes,
		reduce.Change{T: base + 10, Prefix: netip.MustParsePrefix("10.0.0.0/16"), Set: 2},
		reduce.Change{T: base + 20, Prefix: netip.MustParsePrefix("10.1.0.0/16"), Set: 0},
		reduce.Change{T: base + 20, Prefix: netip.MustParsePrefix("10.2.0.0/16"), Set: 2},
	)
	cp := NewCheckpoint(base, end, changes, indextest.Sets(), 2)
	checkPoints(t, cp)
	// Without dropping: base (0 events), base (2), base (4), base+10 (6),
	// base+20 (8). Only the last at each second can be selected.
	want := []cpPoint{{t: 0, idx: 4}, {t: 10, idx: 6}, {t: 20, idx: 8}}
	if len(cp.points) != len(want) {
		t.Fatalf("%d checkpoints, want %d", len(cp.points), len(want))
	}
	for i, w := range want {
		if cp.points[i].t != w.t || cp.points[i].idx != w.idx {
			t.Errorf("checkpoint %d at (t %d, idx %d), want (%d, %d)", i, cp.points[i].t, cp.points[i].idx, w.t, w.idx)
		}
	}
	iv := oracle.FromChanges(end, changes)
	for _, at := range []int64{base, base + 9, base + 10, base + 19, base + 20, end - 1} {
		for i := range 4 {
			q := oracle.Query{IP: netip.AddrFrom4([4]byte{10, byte(i), 1, 1}), T: at}
			got, err := cp.Lookup(q.IP, q.T)
			if err != nil {
				t.Fatal(err)
			}
			if want := noPeers(oracle.Lookup(iv, q)); got != want {
				t.Errorf("%v: Checkpoint %+v, oracle %+v", q, got, want)
			}
		}
	}
}

func TestMapSlicesPropertiesAndErrors(t *testing.T) {
	pParent := netip.MustParsePrefix("10.0.0.0/8")
	pChild := netip.MustParsePrefix("10.1.0.0/16")
	pUnannounced := netip.MustParsePrefix("192.0.2.0/24")
	const base, end = int64(1000), int64(2000)

	changes := []reduce.Change{
		{T: 1005, Prefix: pUnannounced, Set: 0}, // withdrawal only -> ignored
		{T: 1010, Prefix: pParent, Set: 1},
		{T: 1020, Prefix: pChild, Set: 2},
		{T: 1030, Prefix: pChild, Set: 2}, // no-op repeat -> ignored
		{T: 1040, Prefix: pChild, Set: 0},
		{T: 1050, Prefix: pChild, Set: 3},
	}

	ms := NewMapSlices(base, end, changes, indextest.Sets())
	if _, ok := ms.m[pUnannounced]; ok {
		t.Error("withdrawal-only prefix should not be in MapSlices.m")
	}
	for p, ev := range ms.m {
		if cap(ev) != len(ev) {
			t.Errorf("%v: cap(ev)=%d != len(ev)=%d", p, cap(ev), len(ev))
		}
	}

	ip := netip.MustParseAddr("10.1.2.3")
	allocs := testing.AllocsPerRun(100, func() {
		ans, err := ms.Lookup(ip, 1035)
		if err != nil || !ans.Found || ans.Prefix != pChild {
			t.Fatalf("unexpected lookup result: %+v, %v", ans, err)
		}
	})
	if allocs != 0 {
		t.Errorf("MapSlices.Lookup allocs = %v, want 0", allocs)
	}

	for _, at := range []int64{math.MinInt64, base - 1, end, end + 10} {
		if _, err := ms.Lookup(ip, at); !errors.Is(err, index.ErrOutsideWindow) {
			t.Errorf("MapSlices.Lookup(%d) err = %v, want ErrOutsideWindow", at, err)
		}
	}
	if _, err := ms.Lookup(netip.Addr{}, base); !errors.Is(err, index.ErrInvalidAddr) {
		t.Errorf("MapSlices.Lookup(invalid) err = %v, want ErrInvalidAddr", err)
	}

	cp := NewCheckpoint(base, end, changes, indextest.Sets(), 2)
	for _, at := range []int64{math.MinInt64, base - 1, end, end + 10} {
		if _, err := cp.Lookup(ip, at); !errors.Is(err, index.ErrOutsideWindow) {
			t.Errorf("Checkpoint.Lookup(%d) err = %v, want ErrOutsideWindow", at, err)
		}
	}
	if _, err := cp.Lookup(netip.Addr{}, base); !errors.Is(err, index.ErrInvalidAddr) {
		t.Errorf("Checkpoint.Lookup(invalid) err = %v, want ErrInvalidAddr", err)
	}
}

func TestSnapshotSemantics(t *testing.T) {
	// Two UTC days: 2026-11-28 and 2026-11-29.
	// Day 0 has 3 dumps (00:00, 02:00, 04:00) with prefix counts 3, 5, 4 -> median is 4 (at 04:00).
	// Day 1 has 3 dumps (00:00, 02:00, 04:00) with prefix counts 6, 4, 5 -> median is 5 (at 04:00).
	const day0 = int64(1795824000) // 2026-11-28T00:00:00Z
	const day1 = day0 + 86400      // 2026-11-29T00:00:00Z
	const winEnd = day1 + 86400

	peer1 := mrt.PeerKey{Addr: netip.MustParseAddr("192.0.2.1"), ASN: 64496}
	peer2 := mrt.PeerKey{Addr: netip.MustParseAddr("192.0.2.2"), ASN: 64497}
	ignoredPeer := mrt.PeerKey{Addr: netip.MustParseAddr("192.0.2.99"), ASN: 64510}
	peers := []mrt.PeerKey{peer1, peer2}

	p10 := netip.MustParsePrefix("10.0.0.0/8")
	p10sub := netip.MustParsePrefix("10.1.0.0/16")
	p198 := netip.MustParsePrefix("198.51.100.0/24")
	p203 := netip.MustParsePrefix("203.0.113.0/24")
	p192 := netip.MustParsePrefix("192.0.2.0/24")
	pV6 := netip.MustParsePrefix("2001:db8::/32")

	type dumpSpec struct {
		at      int64
		entries []mrt.RIBEntry
	}
	entry := func(at int64, peer mrt.PeerKey, p netip.Prefix, origin uint32) mrt.RIBEntry {
		return mrt.RIBEntry{T: uint32(at), Peer: peer, Prefix: p, Origin: origin} //nolint:gosec // test time fits uint32
	}

	dumps := []dumpSpec{
		// Day 0 00:00 -> 3 prefixes: p10 (AS100+AS200), p198 (AS300), pV6 (AS400).
		{at: day0, entries: []mrt.RIBEntry{
			entry(day0, peer1, p10, 100),
			entry(day0, peer2, p10, 200),
			entry(day0, ignoredPeer, p10, 999), // unlisted peer ignored
			entry(day0, peer1, p198, 300),
			entry(day0, peer2, pV6, 400),
		}},
		// Day 0 02:00 -> 5 prefixes: p10, p10sub, p198, p203, pV6.
		{at: day0 + 7200, entries: []mrt.RIBEntry{
			entry(day0+7200, peer1, p10, 100),
			entry(day0+7200, peer1, p10sub, 150),
			entry(day0+7200, peer1, p198, 300),
			entry(day0+7200, peer2, p203, 500),
			entry(day0+7200, peer2, pV6, 400),
		}},
		// Day 0 04:00 -> 4 prefixes (MEDIAN for Day 0): p10, p10sub, p198, pV6.
		{at: day0 + 14400, entries: []mrt.RIBEntry{
			entry(day0+14400, peer1, p10, 100),
			entry(day0+14400, peer1, p10sub, 151),
			entry(day0+14400, peer1, p198, 300),
			entry(day0+14400, peer2, pV6, 400),
		}},
		// Day 1 00:00 -> 6 prefixes: p10, p10sub, p198, p203, p192, pV6.
		{at: day1, entries: []mrt.RIBEntry{
			entry(day1, peer1, p10, 100),
			entry(day1, peer1, p10sub, 151),
			entry(day1, peer1, p198, 301),
			entry(day1, peer2, p203, 500),
			entry(day1, peer2, p192, 600),
			entry(day1, peer2, pV6, 400),
		}},
		// Day 1 02:00 -> 4 prefixes: p10, p198, p203, pV6.
		{at: day1 + 7200, entries: []mrt.RIBEntry{
			entry(day1+7200, peer1, p10, 100),
			entry(day1+7200, peer1, p198, 301),
			entry(day1+7200, peer2, p203, 500),
			entry(day1+7200, peer2, pV6, 400),
		}},
		// Day 1 04:00 -> 5 prefixes (MEDIAN for Day 1): p10, p10sub, p198, p203, pV6.
		{at: day1 + 14400, entries: []mrt.RIBEntry{
			entry(day1+14400, peer1, p10, 100),
			entry(day1+14400, peer1, p10sub, 152),
			entry(day1+14400, peer1, p198, 301),
			entry(day1+14400, peer2, p203, 500),
			entry(day1+14400, peer2, pV6, 400),
		}},
	}

	// Reduce the same sequence of dumps via reduce.Reducer so the oracle reflects
	// the exact union-level state at every dump timestamp.
	in := reduce.NewInterner()
	var changes []reduce.Change
	red, err := reduce.New(peers, in, func(c reduce.Change) { changes = append(changes, c) })
	if err != nil {
		t.Fatal(err)
	}
	snaps := make([]*Snapshot, 0, len(dumps))
	for i, d := range dumps {
		snaps = append(snaps, SnapshotFromRIB(d.at, d.entries, peers, in))
		yieldDump := func(yield func(mrt.RIBEntry) error) error {
			for _, e := range d.entries {
				if err := yield(e); err != nil {
					return err
				}
			}
			return nil
		}
		if i == 0 {
			if err := red.InitFromRIB(uint32(d.at), yieldDump); err != nil { //nolint:gosec // test timestamp
				t.Fatal(err)
			}
		} else {
			if _, err := red.Resync(uint32(d.at), yieldDump); err != nil { //nolint:gosec // test timestamp
				t.Fatal(err)
			}
		}
	}
	red.Flush()
	iv := oracle.FromChanges(winEnd, changes)

	twoHourly := NewSeries(snaps, TwoHourly, internerSets(in))
	daily := NewSeries(snaps, Daily, internerSets(in))

	if _, ok := twoHourly.SnapshotAt(day0 - 1); ok {
		t.Fatal("TwoHourly should have no snapshot before first dump")
	}
	if got, ok := daily.SnapshotAt(day0 + 100); !ok || got != day0+14400 {
		t.Fatalf("Daily Day 0 snapshot = (%d, %v), want %d", got, ok, day0+14400)
	}
	if got, ok := daily.SnapshotAt(day1 + 100); !ok || got != day1+14400 {
		t.Fatalf("Daily Day 1 snapshot = (%d, %v), want %d", got, ok, day1+14400)
	}
	if _, ok := daily.SnapshotAt(day0 - 86400); ok {
		t.Fatal("Daily should have no snapshot on a day with no dumps")
	}

	addrs := []netip.Addr{
		netip.MustParseAddr("10.1.2.3"),
		netip.MustParseAddr("::ffff:10.1.2.3"),
		netip.MustParseAddr("10.2.0.1"),
		netip.MustParseAddr("198.51.100.42"),
		netip.MustParseAddr("203.0.113.7"),
		netip.MustParseAddr("192.0.2.55"),
		netip.MustParseAddr("2001:db8::1"),
		netip.MustParseAddr("8.8.8.8"),
	}
	times := []int64{
		day0 - 10,
		day0,
		day0 + 3600,
		day0 + 7200,
		day0 + 10000,
		day0 + 14400,
		day0 + 50000,
		day1,
		day1 + 7200,
		day1 + 14400,
		day1 + 40000,
	}

	checkSeries := func(name string, s *Series) {
		t.Helper()
		for _, qt := range times {
			snapT, hasSnap := s.SnapshotAt(qt)
			for _, ip := range addrs {
				got, err := s.Lookup(ip, qt)
				if err != nil {
					t.Fatalf("%s (%v, %d): %v", name, ip, qt, err)
				}
				if !hasSnap {
					if got.Found {
						t.Fatalf("%s (%v, %d): got %+v with no snapshot", name, ip, qt, got)
					}
					continue
				}
				want := oracle.Lookup(iv, oracle.Query{IP: ip, T: snapT})
				want.PeersSeen = 0 // baselines answer origins, not peers seen
				if got.Found != want.Found || got.Prefix != want.Prefix || got.Set != want.Set {
					t.Fatalf("%s (%v, %d) [snap=%d]: got %+v, want %+v", name, ip, qt, snapT, got, want)
				}
			}
		}
	}

	checkSeries("TwoHourly", twoHourly)
	checkSeries("Daily", daily)

	if _, err := twoHourly.Lookup(netip.Addr{}, day0); !errors.Is(err, index.ErrInvalidAddr) {
		t.Errorf("Series.Lookup(invalid) err = %v, want ErrInvalidAddr", err)
	}
}

func internerSets(in *reduce.Interner) [][]uint32 {
	sets := make([][]uint32, in.Len())
	for i := range sets {
		sets[i] = in.Set(uint32(i)) //nolint:gosec // set ids are uint32
	}
	return sets
}

// noPeers drops what the baselines do not answer: how many peers saw it.
func noPeers(a oracle.Answer) oracle.Answer {
	a.PeersSeen = 0
	return a
}
