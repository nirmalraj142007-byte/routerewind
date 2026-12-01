package reduce

import (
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
	r.InitFromRIB(100, []mrt.RIBEntry{
		ribEntry(tp1, pfx2, 20), late,
		ribEntry(tpX, pfx3, 99), // unlisted peer only: not announced
		ribEntry(tp1, pfx1, 10), ribEntry(tp2, pfx1, 11),
		ribEntry(tp1, pfx4, 40), ribEntry(tp1, pfx4, 41), // add-path: last wins
	})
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
	r.InitFromRIB(100, []mrt.RIBEntry{ribEntry(tp1, pfx1, 10), ribEntry(tp1, pfx2, 20)})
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
	d := r.Resync(100, dump)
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
	d = r.Resync(200, dump)
	r.Flush()
	if d.Equal != 3 || d.OnlyState+d.OnlyDump+d.Differ != 0 || len(*got) != 0 {
		t.Fatalf("second resync: %+v, changes %+v", d, *got)
	}
}

// A per-peer difference that leaves the union alone is drift but no Change.
func TestResyncUnionUnchanged(t *testing.T) {
	r, _, got := newTestReducer(t, tp1, tp2)
	r.InitFromRIB(100, []mrt.RIBEntry{ribEntry(tp1, pfx1, 1), ribEntry(tp2, pfx1, 1)})
	d := r.Resync(200, []mrt.RIBEntry{ribEntry(tp1, pfx1, 1)})
	r.Flush()
	if d.Equal != 1 || d.OnlyState != 1 {
		t.Fatalf("drift = %+v", d)
	}
	wantChanges(t, *got, []Change{{T: 100, Prefix: pfx1, Set: 1, PeersSeen: 2}})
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
