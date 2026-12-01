package reduce

import (
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"testing"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
)

func testPeer(ip string, asn uint32) mrt.PeerKey {
	return mrt.PeerKey{Addr: netip.MustParseAddr(ip), ASN: asn}
}

func TestNewErrors(t *testing.T) {
	in := NewInterner()
	if _, err := New(nil, nil, nil); err == nil {
		t.Fatal("New with nil interner: want error")
	}

	dup := testPeer("192.0.2.1", 64501)
	if _, err := New([]mrt.PeerKey{dup, dup}, in, nil); err == nil {
		t.Fatal("New with duplicate peer: want error")
	}

	var peers33 []mrt.PeerKey
	for i := range 33 {
		peers33 = append(peers33, testPeer(fmt.Sprintf("192.0.2.%d", i+1), uint32(64500+i)))
	}
	if _, err := New(peers33, in, nil); err == nil {
		t.Fatal("New with 33 peers: want error")
	}
	if _, err := New(peers33[:MaxPeers], in, nil); err != nil {
		t.Fatalf("New with %d peers: %v", MaxPeers, err)
	}
}

func TestReducerTable(t *testing.T) {
	p1 := testPeer("192.0.2.1", 64501)
	p2 := testPeer("192.0.2.2", 64502)
	p3 := testPeer("2001:db8::1", 64503)
	unlisted := testPeer("198.51.100.9", 64599)

	pfxA := netip.MustParsePrefix("203.0.113.0/24")
	pfxB := netip.MustParsePrefix("198.51.100.0/24")
	pfxV6 := netip.MustParsePrefix("2001:db8:1::/48")

	type step struct {
		upd   *mrt.Update
		state *mrt.StateChange
		want  []Change
	}

	tests := []struct {
		name  string
		steps []step
		check func(t *testing.T, r *Reducer, in *Interner)
	}{
		{
			name: "single peer announce, repeat, withdraw",
			steps: []step{
				{
					upd:  &mrt.Update{T: 10, Peer: p1, Prefix: pfxA, Origin: 15169},
					want: []Change{{T: 10, Prefix: pfxA, Set: 1, PeersSeen: 1}},
				},
				{
					upd:  &mrt.Update{T: 11, Peer: p1, Prefix: pfxA, Origin: 15169},
					want: nil,
				},
				{
					upd:  &mrt.Update{T: 12, Peer: p1, Prefix: pfxA, Withdraw: true},
					want: []Change{{T: 12, Prefix: pfxA, Set: 0, PeersSeen: 0}},
				},
				{
					upd:  &mrt.Update{T: 13, Peer: p1, Prefix: pfxA, Withdraw: true},
					want: nil,
				},
			},
			check: func(t *testing.T, r *Reducer, in *Interner) {
				set, ps, ok := r.Current(pfxA)
				if !ok || set != 0 || ps != 0 {
					t.Fatalf("Current = (%d, %d, %v), want (0, 0, true)", set, ps, ok)
				}
				if got := in.Set(1); !slices.Equal(got, []uint32{15169}) {
					t.Fatalf("Set(1) = %v, want [15169]", got)
				}
			},
		},
		{
			name: "two peers different origins and same-origin peers_seen snapshot",
			steps: []step{
				{
					upd:  &mrt.Update{T: 10, Peer: p1, Prefix: pfxA, Origin: 200},
					want: []Change{{T: 10, Prefix: pfxA, Set: 1, PeersSeen: 1}},
				},
				{
					// Same origin from p2: union unchanged, no Change, PeersSeen stays 1.
					upd:  &mrt.Update{T: 20, Peer: p2, Prefix: pfxA, Origin: 200},
					want: nil,
				},
				{
					// p3 brings a different origin -> union becomes {100, 200}, PeersSeen snapshot = 3.
					upd:  &mrt.Update{T: 30, Peer: p3, Prefix: pfxA, Origin: 100},
					want: []Change{{T: 30, Prefix: pfxA, Set: 2, PeersSeen: 3}},
				},
				{
					// p1 withdraws, p2 still holds 200 -> union stays {100, 200}, no Change.
					upd:  &mrt.Update{T: 40, Peer: p1, Prefix: pfxA, Withdraw: true},
					want: nil,
				},
				{
					// p2 withdraws -> union shrinks to {100}, PeersSeen = 1.
					upd:  &mrt.Update{T: 50, Peer: p2, Prefix: pfxA, Withdraw: true},
					want: []Change{{T: 50, Prefix: pfxA, Set: 3, PeersSeen: 1}},
				},
			},
			check: func(t *testing.T, r *Reducer, in *Interner) {
				if got := in.Set(2); !slices.Equal(got, []uint32{100, 200}) {
					t.Fatalf("Set(2) = %v, want [100 200]", got)
				}
				set, ps, ok := r.Current(pfxA)
				if !ok || set != 3 || ps != 1 {
					t.Fatalf("Current = (%d, %d, %v), want (3, 1, true)", set, ps, ok)
				}
			},
		},
		{
			name: "AS_SET origin stays distinct value",
			steps: []step{
				{
					upd:  &mrt.Update{T: 10, Peer: p1, Prefix: pfxA, Origin: 64500},
					want: []Change{{T: 10, Prefix: pfxA, Set: 1, PeersSeen: 1}},
				},
				{
					upd:  &mrt.Update{T: 20, Peer: p2, Prefix: pfxA, Origin: mrt.ASSetOrigin, ASSet: true},
					want: []Change{{T: 20, Prefix: pfxA, Set: 2, PeersSeen: 2}},
				},
			},
			check: func(t *testing.T, r *Reducer, in *Interner) {
				if got := in.Set(2); !slices.Equal(got, []uint32{64500, mrt.ASSetOrigin}) {
					t.Fatalf("Set(2) = %v, want [64500 %d]", got, mrt.ASSetOrigin)
				}
			},
		},
		{
			name: "unlisted peer changes nothing",
			steps: []step{
				{
					upd:  &mrt.Update{T: 10, Peer: unlisted, Prefix: pfxA, Origin: 111},
					want: nil,
				},
				{
					state: &mrt.StateChange{T: 11, Peer: unlisted, Old: mrt.StateEstablished, New: 1},
					want:  nil,
				},
			},
			check: func(t *testing.T, r *Reducer, _ *Interner) {
				if len(r.Prefixes()) != 0 {
					t.Fatalf("Prefixes = %v, want empty", r.Prefixes())
				}
				if _, _, ok := r.Current(pfxA); ok {
					t.Fatal("Current(pfxA) ok = true, want false")
				}
			},
		},
		{
			name: "session reset withdraws only that peer in ascending prefix-id order",
			steps: []step{
				{
					upd:  &mrt.Update{T: 10, Peer: p1, Prefix: pfxB, Origin: 100},
					want: []Change{{T: 10, Prefix: pfxB, Set: 1, PeersSeen: 1}},
				},
				{
					upd:  &mrt.Update{T: 11, Peer: p1, Prefix: pfxV6, Origin: 200},
					want: []Change{{T: 11, Prefix: pfxV6, Set: 2, PeersSeen: 1}},
				},
				{
					upd:  &mrt.Update{T: 12, Peer: p2, Prefix: pfxV6, Origin: 300},
					want: []Change{{T: 12, Prefix: pfxV6, Set: 3, PeersSeen: 2}},
				},
				{
					// p2 also announces pfxA after pfxB and pfxV6.
					upd:  &mrt.Update{T: 13, Peer: p2, Prefix: pfxA, Origin: 400},
					want: []Change{{T: 13, Prefix: pfxA, Set: 4, PeersSeen: 1}},
				},
				{
					// Non-reset transition (Idle -> Established) does nothing.
					state: &mrt.StateChange{T: 14, Peer: p1, Old: 1, New: mrt.StateEstablished},
					want:  nil,
				},
				{
					// p1 leaves Established: pfxB (id 0) withdrawn to Set 0, pfxV6 (id 1) shrinks to {300}. pfxA untouched.
					state: &mrt.StateChange{T: 20, Peer: p1, Old: mrt.StateEstablished, New: 1},
					want: []Change{
						{T: 20, Prefix: pfxB, Set: 0, PeersSeen: 0},
						{T: 20, Prefix: pfxV6, Set: 5, PeersSeen: 1},
					},
				},
			},
			check: func(t *testing.T, r *Reducer, in *Interner) {
				if got := r.Prefixes(); !slices.Equal(got, []netip.Prefix{pfxB, pfxV6, pfxA}) {
					t.Fatalf("Prefixes() = %v, want [%v %v %v]", got, pfxB, pfxV6, pfxA)
				}
				if s, ps, ok := r.Current(pfxA); !ok || s != 4 || ps != 1 {
					t.Fatalf("Current(pfxA) = (%d, %d, %v), want (4, 1, true)", s, ps, ok)
				}
				if s, ps, ok := r.Current(pfxV6); !ok || !slices.Equal(in.Set(s), []uint32{300}) || ps != 1 {
					t.Fatalf("Current(pfxV6) = (%v, %d, %v), want ([300], 1, true)", in.Set(s), ps, ok)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := NewInterner()
			var got []Change
			r, err := New([]mrt.PeerKey{p1, p2, p3}, in, func(c Change) {
				got = append(got, c)
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			for i, st := range tc.steps {
				got = got[:0]
				if st.upd != nil {
					r.ApplyUpdate(*st.upd)
				}
				if st.state != nil {
					r.ApplyState(*st.state)
				}
				r.Flush() // every step has its own second
				if !slices.Equal(got, st.want) {
					t.Fatalf("step %d: got %+v, want %+v", i, got, st.want)
				}
			}
			if tc.check != nil {
				tc.check(t, r, in)
			}
		})
	}
}

func TestProp_ReducerMatchesModel(t *testing.T) {
	// Pool of prefixes mixing IPv4 and IPv6, including nested covers.
	v4Pool := []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("10.1.0.0/16"),
		netip.MustParsePrefix("10.1.2.0/24"),
		netip.MustParsePrefix("10.1.2.0/25"),
		netip.MustParsePrefix("10.1.2.128/25"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("172.16.4.0/22"),
		netip.MustParsePrefix("172.16.4.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("192.0.2.64/26"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
	}
	v6Pool := []netip.Prefix{
		netip.MustParsePrefix("2001:db8::/32"),
		netip.MustParsePrefix("2001:db8:1::/48"),
		netip.MustParsePrefix("2001:db8:1:2::/64"),
		netip.MustParsePrefix("2001:db8:1:3::/64"),
		netip.MustParsePrefix("2001:db8:2::/48"),
		netip.MustParsePrefix("2606:4700::/32"),
		netip.MustParsePrefix("2606:4700:4700::/48"),
		netip.MustParsePrefix("2a00:1450::/32"),
		netip.MustParsePrefix("2a00:1450:4001::/48"),
		netip.MustParsePrefix("2001:4860::/32"),
		netip.MustParsePrefix("2001:4860:4860::/48"),
		netip.MustParsePrefix("2400:cb00::/32"),
	}

	origins := []uint32{1, 2, 3, 4, 5, mrt.ASSetOrigin}
	peers := []mrt.PeerKey{
		testPeer("192.0.2.1", 64501),
		testPeer("192.0.2.2", 64502),
		testPeer("2001:db8::1", 64503),
	}

	unlisted := testPeer("198.51.100.9", 64599)

	type ppKey struct {
		peer int
		pfx  netip.Prefix
	}

	rapid.Check(t, func(rt *rapid.T) {
		// Pick 10 IPv4 and 10 IPv6 prefixes (20 total, with nested prefixes).
		v4Perm := rapid.Permutation(v4Pool).Draw(rt, "v4perm")
		v6Perm := rapid.Permutation(v6Pool).Draw(rt, "v6perm")
		prefixes := make([]netip.Prefix, 0, 20)
		prefixes = append(prefixes, v4Perm[:10]...)
		prefixes = append(prefixes, v6Perm[:10]...)

		in := NewInterner()
		var emitted []Change
		r, err := New(peers, in, func(c Change) {
			emitted = append(emitted, c)
		})
		if err != nil {
			rt.Fatalf("New: %v", err)
		}

		model := make(map[ppKey]uint32)
		union := func(pfx netip.Prefix) (set []uint32, peersSeen uint8) {
			for pi := range peers {
				if o := model[ppKey{pi, pfx}]; o != 0 {
					peersSeen++
					if !slices.Contains(set, o) {
						set = append(set, o)
					}
				}
			}
			slices.Sort(set)
			return set, peersSeen
		}
		// visible is what a reader sees for a prefix: the set, and the
		// peers_seen snapshot taken when the set last changed.
		type visible struct {
			set       []uint32
			peersSeen uint8
		}
		live := make(map[netip.Prefix]visible)   // after the last event
		closed := make(map[netip.Prefix]visible) // when the last second ended
		track := func() {
			for _, pfx := range prefixes {
				set, ps := union(pfx)
				switch {
				case slices.Equal(set, closed[pfx].set):
					live[pfx] = closed[pfx]
				case !slices.Equal(set, live[pfx].set):
					live[pfx] = visible{set, ps}
				}
			}
		}

		replayed := make(map[netip.Prefix]Change)
		// closeSecond checks the Changes emitted for second sec against the
		// model as it was when sec ended.
		closeSecond := func(sec uint32) {
			idOf := make(map[netip.Prefix]int)
			for id, p := range r.Prefixes() {
				idOf[p] = id
			}
			prevID := -1
			for _, c := range emitted {
				if c.T != sec {
					rt.Fatalf("Change.T = %d, want %d", c.T, sec)
				}
				if prev, ok := replayed[c.Prefix]; ok {
					if prev.Set == c.Set {
						rt.Fatalf("consecutive Changes for %v carry same Set %d", c.Prefix, c.Set)
					}
					if prev.T >= c.T {
						rt.Fatalf("consecutive Changes for %v at T %d, %d", c.Prefix, prev.T, c.T)
					}
				} else if c.Set == 0 {
					rt.Fatalf("first Change for %v has Set 0", c.Prefix)
				}
				if id := idOf[c.Prefix]; id <= prevID {
					rt.Fatalf("second %d: prefix-id order violated (%d <= %d)", sec, id, prevID)
				} else {
					prevID = id
				}
				replayed[c.Prefix] = c
			}
			emitted = emitted[:0]
			for _, pfx := range prefixes {
				want, got := live[pfx], replayed[pfx]
				if !slices.Equal(in.Set(got.Set), want.set) || got.PeersSeen != want.peersSeen {
					rt.Fatalf("second %d prefix %v: replayed %v (peers %d) != model %v (peers %d)",
						sec, pfx, in.Set(got.Set), got.PeersSeen, want.set, want.peersSeen)
				}
				closed[pfx] = want
			}
		}

		// drawDump draws a snapshot, sometimes close to the model, sometimes
		// unrelated, in prefix order, with entries of an unlisted peer mixed in.
		drawDump := func() (entries []mrt.RIBEntry, snap map[ppKey]uint32) {
			snap = make(map[ppKey]uint32)
			near := rapid.Bool().Draw(rt, "near")
			for _, pfx := range prefixes {
				for pi := range peers {
					var o uint32
					if near && rapid.IntRange(0, 4).Draw(rt, "keep") > 0 {
						o = model[ppKey{pi, pfx}]
					} else if rapid.Bool().Draw(rt, "has") {
						o = rapid.SampledFrom(origins).Draw(rt, "orig")
					}
					if o == 0 {
						continue
					}
					snap[ppKey{pi, pfx}] = o
					entries = append(entries, mrt.RIBEntry{Peer: peers[pi], Prefix: pfx, Origin: o, ASSet: o == mrt.ASSetOrigin})
				}
				if rapid.IntRange(0, 9).Draw(rt, "unlisted") == 0 {
					entries = append(entries, mrt.RIBEntry{Peer: unlisted, Prefix: pfx, Origin: 77})
				}
			}
			return entries, snap
		}

		curT := uint32(1_700_000_000)
		if rapid.Bool().Draw(rt, "init") {
			entries, snap := drawDump()
			if err := r.InitFromRIB(curT, dumpOf(entries...)); err != nil {
				rt.Fatal(err)
			}
			model = snap
			track()
		}

		nEvents := rapid.IntRange(1, 200).Draw(rt, "events")
		for ev := range nEvents {
			prevT := curT
			curT += uint32(rapid.IntRange(0, 3).Draw(rt, "dt")) //nolint:gosec // bounded 0..3

			kind := rapid.IntRange(0, 19).Draw(rt, "kind")
			pIdx := rapid.IntRange(0, len(peers)-1).Draw(rt, "peer")
			var apply func()
			switch {
			case kind < 10: // announce
				pfx := rapid.SampledFrom(prefixes).Draw(rt, "pfx")
				orig := rapid.SampledFrom(origins).Draw(rt, "orig")
				r.ApplyUpdate(mrt.Update{T: curT, Peer: peers[pIdx], Prefix: pfx, Origin: orig, ASSet: orig == mrt.ASSetOrigin})
				apply = func() { model[ppKey{pIdx, pfx}] = orig }
			case kind < 17: // withdraw
				pfx := rapid.SampledFrom(prefixes).Draw(rt, "pfx")
				r.ApplyUpdate(mrt.Update{T: curT, Peer: peers[pIdx], Prefix: pfx, Withdraw: true})
				apply = func() { delete(model, ppKey{pIdx, pfx}) }
			case kind < 19: // session reset
				newState := uint16(rapid.IntRange(1, 5).Draw(rt, "newState")) //nolint:gosec // bounded 1..5 != 6
				r.ApplyState(mrt.StateChange{T: curT, Peer: peers[pIdx], Old: mrt.StateEstablished, New: newState})
				apply = func() {
					for _, pfx := range prefixes {
						delete(model, ppKey{pIdx, pfx})
					}
				}
			default: // resync with a table dump
				entries, snap := drawDump()
				want := Drift{T: curT, PerPeer: make([]PeerDrift, len(peers))}
				for pi := range peers {
					pd := &want.PerPeer[pi]
					pd.Peer = peers[pi]
					for _, pfx := range prefixes {
						was, is := model[ppKey{pi, pfx}], snap[ppKey{pi, pfx}]
						switch {
						case was == 0 && is == 0:
						case was == is:
							pd.Equal++
						case is == 0:
							pd.OnlyState++
						case was == 0:
							pd.OnlyDump++
						default:
							pd.Differ++
						}
					}
					want.Equal += pd.Equal
					want.OnlyState += pd.OnlyState
					want.OnlyDump += pd.OnlyDump
					want.Differ += pd.Differ
				}
				if got, err := r.Resync(curT, dumpOf(entries...)); err != nil || !reflect.DeepEqual(got, want) {
					rt.Fatalf("event %d: drift %+v (err %v), want %+v", ev, got, err, want)
				}
				apply = func() { model = snap }
			}

			if curT > prevT {
				closeSecond(prevT) // against the model before this event
			} else if len(emitted) != 0 {
				rt.Fatalf("event %d: %d Changes emitted before second %d ended", ev, len(emitted), curT)
			}
			apply()
			track()

			// Current always shows the live state, held changes included.
			for _, pfx := range prefixes {
				set, ps, _ := r.Current(pfx)
				if want := live[pfx]; !slices.Equal(in.Set(set), want.set) || ps != want.peersSeen {
					rt.Fatalf("event %d prefix %v: Current = %v (peers %d), model %v (peers %d)",
						ev, pfx, in.Set(set), ps, want.set, want.peersSeen)
				}
			}
		}
		r.Flush()
		closeSecond(curT)
	})
}
