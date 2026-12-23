package reduce

import (
	"errors"
	"net/netip"
	"reflect"
	"slices"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
)

var (
	tp1 = testPeer("192.0.2.1", 64501)
	tp2 = testPeer("192.0.2.2", 64502)
	tpX = testPeer("198.51.100.9", 64599) // never listed

	pfx1 = netip.MustParsePrefix("203.0.113.0/24")
	pfx2 = netip.MustParsePrefix("198.51.100.0/24")
	pfx3 = netip.MustParsePrefix("192.0.2.0/24")
	pfx4 = netip.MustParsePrefix("10.0.0.0/8")
)

func newTestReducer(t *testing.T, peers ...mrt.PeerKey) (*Reducer, *Interner, *[]Change) {
	t.Helper()
	in := NewInterner()
	got := &[]Change{}
	r, err := New(peers, in, func(c Change) { *got = append(*got, c) })
	if err != nil {
		t.Fatal(err)
	}
	return r, in, got
}

func announce(t uint32, p mrt.PeerKey, pfx netip.Prefix, origin uint32) mrt.Update {
	return mrt.Update{T: t, Peer: p, Prefix: pfx, Origin: origin}
}

func ribEntry(p mrt.PeerKey, pfx netip.Prefix, origin uint32) mrt.RIBEntry {
	return mrt.RIBEntry{T: 100, Peer: p, Prefix: pfx, Origin: origin}
}

// dumpOf streams entries as a complete dump.
func dumpOf(entries ...mrt.RIBEntry) Dump {
	return func(yield func(mrt.RIBEntry) error) error {
		for _, e := range entries {
			if err := yield(e); err != nil {
				return err
			}
		}
		return nil
	}
}

func mustInit(t testing.TB, r *Reducer, dumpTime uint32, d Dump) {
	t.Helper()
	if err := r.InitFromRIB(dumpTime, d); err != nil {
		t.Fatal(err)
	}
}

func mustResync(t testing.TB, r *Reducer, dumpTime uint32, d Dump) Drift {
	t.Helper()
	drift, err := r.Resync(dumpTime, d)
	if err != nil {
		t.Fatal(err)
	}
	return drift
}

func wantChanges(t *testing.T, got, want []Change) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("changes:\n got %+v\nwant %+v", got, want)
	}
}

func TestInitFromRIB(t *testing.T) {
	r, in, got := newTestReducer(t, tp1, tp2)
	late := ribEntry(tp2, pfx2, 20)
	late.T = 117 // written 17 s into the dump: still taken at the dump time
	mustInit(t, r, 100, dumpOf(
		ribEntry(tp1, pfx2, 20), late,
		ribEntry(tpX, pfx3, 99), // unlisted peer only: not announced
		ribEntry(tp1, pfx1, 10), ribEntry(tp2, pfx1, 11),
		ribEntry(tp1, pfx4, 40), ribEntry(tp1, pfx4, 41), // add-path: last wins
	))
	if len(*got) != 0 {
		t.Fatalf("baseline emitted before the second ended: %+v", *got)
	}
	r.Flush()
	wantChanges(t, *got, []Change{
		{T: 100, Prefix: pfx2, Set: 1, PeersSeen: 2},
		{T: 100, Prefix: pfx1, Set: 2, PeersSeen: 2},
		{T: 100, Prefix: pfx4, Set: 3, PeersSeen: 1},
	})
	for id, want := range map[uint32][]uint32{1: {20}, 2: {10, 11}, 3: {41}} {
		if s := in.Set(id); !slices.Equal(s, want) {
			t.Errorf("Set(%d) = %v, want %v", id, s, want)
		}
	}
	if p := r.Prefixes(); !slices.Equal(p, []netip.Prefix{pfx2, pfx1, pfx4}) {
		t.Errorf("Prefixes = %v", p)
	}
}

func TestInitFromRIBCollapsesSameSecondRecords(t *testing.T) {
	r, _, got := newTestReducer(t, tp1)
	mustInit(t, r, 100, dumpOf(ribEntry(tp1, pfx1, 10), ribEntry(tp1, pfx2, 20)))
	r.ApplyUpdate(announce(100, tp1, pfx1, 11))
	r.ApplyUpdate(mrt.Update{T: 100, Peer: tp1, Prefix: pfx2, Withdraw: true})
	r.Flush()
	// One Change for pfx1 with the last state; pfx2 was never visible.
	wantChanges(t, *got, []Change{{T: 100, Prefix: pfx1, Set: 3, PeersSeen: 1}})
}

func TestResync(t *testing.T) {
	r, in, got := newTestReducer(t, tp1, tp2)
	for i, p := range []netip.Prefix{pfx1, pfx2, pfx3} {
		r.ApplyUpdate(announce(50, tp1, p, uint32(i+1))) //nolint:gosec // small test index
	}
	r.ApplyUpdate(announce(60, tp1, pfx1, 1)) // repeat: closes second 50
	*got = (*got)[:0]

	dump := []mrt.RIBEntry{
		ribEntry(tp1, pfx1, 1), // equal
		// pfx2: only in the state
		ribEntry(tp1, pfx3, 33), // differs
		ribEntry(tp1, pfx4, 4),  // only in the dump
		ribEntry(tpX, pfx2, 99), // unlisted peer: ignored
	}
	d := mustResync(t, r, 100, dumpOf(dump...))
	want := Drift{
		T: 100, Equal: 1, OnlyState: 1, OnlyDump: 1, Differ: 1,
		PerPeer: []PeerDrift{
			{Peer: tp1, Equal: 1, OnlyState: 1, OnlyDump: 1, Differ: 1},
			{Peer: tp2},
		},
	}
	if !reflect.DeepEqual(d, want) {
		t.Fatalf("drift = %+v, want %+v", d, want)
	}
	if d.Agreement() != 0.25 || d.PerPeer[0].Agreement() != 0.25 || d.PerPeer[1].Agreement() != 1 {
		t.Errorf("agreement = %v, per peer %v %v", d.Agreement(), d.PerPeer[0].Agreement(), d.PerPeer[1].Agreement())
	}
	r.Flush()
	if len(*got) != 3 {
		t.Fatalf("got %d changes, want 3: %+v", len(*got), *got)
	}
	for i, w := range []struct {
		p    netip.Prefix
		asns []uint32
	}{{pfx2, nil}, {pfx3, []uint32{33}}, {pfx4, []uint32{4}}} {
		c := (*got)[i]
		if c.T != 100 || c.Prefix != w.p || !slices.Equal(in.Set(c.Set), w.asns) {
			t.Errorf("change %d = %+v (%v), want %v %v", i, c, in.Set(c.Set), w.p, w.asns)
		}
	}

	// The state equals the dump: comparing again finds no drift, no Change.
	*got = (*got)[:0]
	d = mustResync(t, r, 200, dumpOf(dump...))
	r.Flush()
	if d.Equal != 3 || d.OnlyState+d.OnlyDump+d.Differ != 0 || len(*got) != 0 {
		t.Fatalf("second resync: %+v, changes %+v", d, *got)
	}
}

// A per-peer difference that leaves the union alone is drift but no Change.
func TestResyncUnionUnchanged(t *testing.T) {
	r, _, got := newTestReducer(t, tp1, tp2)
	mustInit(t, r, 100, dumpOf(ribEntry(tp1, pfx1, 1), ribEntry(tp2, pfx1, 1)))
	d := mustResync(t, r, 200, dumpOf(ribEntry(tp1, pfx1, 1)))
	r.Flush()
	if d.Equal != 1 || d.OnlyState != 1 {
		t.Fatalf("drift = %+v", d)
	}
	wantChanges(t, *got, []Change{{T: 100, Prefix: pfx1, Set: 1, PeersSeen: 2}})
}

// A dump that fails midway is dropped: the Reducer, its prefix ids and the held
// second stay as they were, whatever the dump listed before the failure.
func TestFailedDumpLeavesStateAlone(t *testing.T) {
	errDump := errors.New("truncated")
	failing := func(yield func(mrt.RIBEntry) error) error {
		for _, e := range []mrt.RIBEntry{ribEntry(tp1, pfx1, 9), ribEntry(tp1, pfx2, 8), ribEntry(tp2, pfx3, 7)} {
			if err := yield(e); err != nil {
				return err
			}
		}
		return errDump
	}
	r, in, got := newTestReducer(t, tp1, tp2)
	ref, refIn, want := newTestReducer(t, tp1, tp2)
	both := func(u mrt.Update) { r.ApplyUpdate(u); ref.ApplyUpdate(u) }

	if err := r.InitFromRIB(40, failing); !errors.Is(err, errDump) {
		t.Fatalf("InitFromRIB: err = %v, want %v", err, errDump)
	}
	both(announce(50, tp1, pfx1, 1))
	if _, err := r.Resync(60, failing); !errors.Is(err, errDump) {
		t.Fatalf("Resync: err = %v, want %v", err, errDump)
	}
	if len(*got) != 0 {
		t.Fatalf("failed dump ended the second: %+v", *got)
	}
	both(announce(50, tp2, pfx4, 4)) // still second 50
	both(announce(61, tp1, pfx3, 3)) // ids as if the dump had never been read
	both(announce(61, tp2, pfx2, 2))
	dump := dumpOf(ribEntry(tp1, pfx1, 1), ribEntry(tp2, pfx2, 20))
	if d, w := mustResync(t, r, 70, dump), mustResync(t, ref, 70, dump); !reflect.DeepEqual(d, w) {
		t.Errorf("drift = %+v, want %+v", d, w)
	}
	r.Flush()
	ref.Flush()
	wantChanges(t, *got, *want)
	if !slices.Equal(r.Prefixes(), ref.Prefixes()) || in.Len() != refIn.Len() {
		t.Errorf("prefixes %v, %d sets; want %v, %d sets", r.Prefixes(), in.Len(), ref.Prefixes(), refIn.Len())
	}
}

func TestSameSecondKeepsLast(t *testing.T) {
	r, in, got := newTestReducer(t, tp1)
	for _, o := range []uint32{1, 2, 3} {
		r.ApplyUpdate(announce(10, tp1, pfx1, o))
	}
	r.Flush()
	if len(*got) != 1 || (*got)[0].T != 10 || !slices.Equal(in.Set((*got)[0].Set), []uint32{3}) {
		t.Fatalf("got %+v, want one Change at 10 with the last set", *got)
	}
}

func TestSameSecondReturnEmitsNothing(t *testing.T) {
	r, _, got := newTestReducer(t, tp1, tp2)
	r.ApplyUpdate(announce(10, tp1, pfx1, 1))
	r.ApplyUpdate(announce(11, tp2, pfx1, 1)) // union unchanged
	r.ApplyUpdate(announce(12, tp1, pfx1, 2)) // A -> B
	r.ApplyUpdate(announce(12, tp1, pfx1, 1)) // B -> A
	r.Flush()
	wantChanges(t, *got, []Change{{T: 10, Prefix: pfx1, Set: 1, PeersSeen: 1}})
	// No visible change, so the peers_seen snapshot stays as emitted.
	if set, ps, _ := r.Current(pfx1); set != 1 || ps != 1 {
		t.Fatalf("Current = %d, %d; want 1, 1", set, ps)
	}
}

func TestConsecutiveSeconds(t *testing.T) {
	r, _, got := newTestReducer(t, tp1)
	r.ApplyUpdate(announce(10, tp1, pfx1, 1))
	r.ApplyUpdate(announce(11, tp1, pfx1, 2))
	r.Flush()
	wantChanges(t, *got, []Change{
		{T: 10, Prefix: pfx1, Set: 1, PeersSeen: 1},
		{T: 11, Prefix: pfx1, Set: 2, PeersSeen: 1},
	})
}

func TestSecondEmitsInPrefixIDOrder(t *testing.T) {
	r, _, got := newTestReducer(t, tp1)
	for _, p := range []netip.Prefix{pfx1, pfx2, pfx3} {
		r.ApplyUpdate(announce(10, tp1, p, 1))
	}
	for _, p := range []netip.Prefix{pfx3, pfx1, pfx2} {
		r.ApplyUpdate(announce(11, tp1, p, 2))
	}
	r.Flush()
	var order []netip.Prefix
	for _, c := range (*got)[3:] {
		order = append(order, c.Prefix)
	}
	if !slices.Equal(order, []netip.Prefix{pfx1, pfx2, pfx3}) {
		t.Fatalf("order = %v", order)
	}
}

// A record stamped before the current second joins the current second.
func TestLateRecordJoinsCurrentSecond(t *testing.T) {
	r, _, got := newTestReducer(t, tp1)
	r.ApplyUpdate(announce(10, tp1, pfx1, 1))
	r.ApplyUpdate(announce(12, tp1, pfx1, 2))
	r.ApplyUpdate(announce(11, tp1, pfx1, 3))
	r.Flush()
	wantChanges(t, *got, []Change{
		{T: 10, Prefix: pfx1, Set: 1, PeersSeen: 1},
		{T: 12, Prefix: pfx1, Set: 3, PeersSeen: 1},
	})
}

// TestSeal: after Seal, a record stamped at or before the sealed second goes
// to the next second instead of joining the emitted one.
func TestSeal(t *testing.T) {
	r, _, got := newTestReducer(t, tp1)
	r.ApplyUpdate(announce(100, tp1, pfx1, 10))
	r.Seal()
	wantChanges(t, *got, []Change{{T: 100, Prefix: pfx1, Set: 1, PeersSeen: 1}})
	r.ApplyUpdate(announce(99, tp1, pfx1, 11)) // late
	r.ApplyUpdate(announce(100, tp1, pfx2, 12))
	r.ApplyUpdate(announce(101, tp1, pfx2, 13)) // the second it was moved to
	r.Flush()
	wantChanges(t, *got, []Change{
		{T: 100, Prefix: pfx1, Set: 1, PeersSeen: 1},
		{T: 101, Prefix: pfx1, Set: 2, PeersSeen: 1},
		{T: 101, Prefix: pfx2, Set: 4, PeersSeen: 1},
	})
}

// TestResyncEach: every differing pair is reported once, with AddPath set when
// the dump lists it more than once.
func TestResyncEach(t *testing.T) {
	peers := []mrt.PeerKey{
		{Addr: netip.MustParseAddr("192.0.2.1"), ASN: 64501},
		{Addr: netip.MustParseAddr("192.0.2.2"), ASN: 64502},
	}
	r, err := New(peers, NewInterner(), nil)
	if err != nil {
		t.Fatal(err)
	}
	a, b, c := netip.MustParsePrefix("10.1.0.0/16"), netip.MustParsePrefix("10.2.0.0/16"), netip.MustParsePrefix("10.3.0.0/16")
	dumpOf := func(es ...mrt.RIBEntry) Dump {
		return func(yield func(mrt.RIBEntry) error) error {
			for _, e := range es {
				if err := yield(e); err != nil {
					return err
				}
			}
			return nil
		}
	}
	entry := func(peer int, p netip.Prefix, origin uint32) mrt.RIBEntry {
		return mrt.RIBEntry{Peer: peers[peer], Prefix: p, Origin: origin}
	}
	if err := r.InitFromRIB(100, dumpOf(entry(0, a, 1), entry(1, a, 1), entry(0, b, 2))); err != nil {
		t.Fatal(err)
	}
	var got []Disagreement
	// b is listed twice by peer 1 and once, unchanged, by peer 0.
	d, err := r.ResyncEach(200, dumpOf(entry(0, a, 9), entry(0, b, 2), entry(1, b, 3), entry(1, b, 4), entry(1, c, 5), entry(1, c, 5)),
		func(x Disagreement) { got = append(got, x) })
	if err != nil {
		t.Fatal(err)
	}
	want := []Disagreement{
		{Peer: peers[0], Prefix: a, State: 1, Dump: 9},
		{Peer: peers[1], Prefix: a, State: 1},
		{Peer: peers[1], Prefix: b, Dump: 4, AddPath: true},
		{Peer: peers[1], Prefix: c, Dump: 5, AddPath: true},
	}
	if !slices.Equal(got, want) {
		t.Errorf("disagreements %+v, want %+v", got, want)
	}
	if n := d.OnlyState + d.OnlyDump + d.Differ; n != len(want) || d.Equal != 1 {
		t.Errorf("drift %+v", d)
	}
}
