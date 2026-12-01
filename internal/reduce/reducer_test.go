package reduce

import (
	"fmt"
	"net/netip"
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
		replayed := make(map[netip.Prefix]uint32)
		replayedPeers := make(map[netip.Prefix]uint8)
		hasChanged := make(map[netip.Prefix]bool)

		nEvents := rapid.IntRange(1, 200).Draw(rt, "events")
		curT := uint32(1_700_000_000)

		for ev := range nEvents {
			curT += uint32(rapid.IntRange(0, 3).Draw(rt, "dt")) //nolint:gosec // bounded 0..3
			emitted = emitted[:0]

			kind := rapid.IntRange(0, 9).Draw(rt, "kind")
			pIdx := rapid.IntRange(0, len(peers)-1).Draw(rt, "peer")
			switch {
			case kind < 5: // announce
				pfx := prefixes[rapid.IntRange(0, len(prefixes)-1).Draw(rt, "pfx")]
				orig := origins[rapid.IntRange(0, len(origins)-1).Draw(rt, "orig")]
				r.ApplyUpdate(mrt.Update{
					T:      curT,
					Peer:   peers[pIdx],
					Prefix: pfx,
					Origin: orig,
					ASSet:  orig == mrt.ASSetOrigin,
				})
				model[ppKey{pIdx, pfx}] = orig
			case kind < 9: // withdraw
				pfx := prefixes[rapid.IntRange(0, len(prefixes)-1).Draw(rt, "pfx")]
				r.ApplyUpdate(mrt.Update{
					T:        curT,
					Peer:     peers[pIdx],
					Prefix:   pfx,
					Withdraw: true,
				})
				delete(model, ppKey{pIdx, pfx})
			default: // reset
				newState := uint16(rapid.IntRange(1, 5).Draw(rt, "newState")) //nolint:gosec // bounded 1..5 != 6
				r.ApplyState(mrt.StateChange{
					T:    curT,
					Peer: peers[pIdx],
					Old:  mrt.StateEstablished,
					New:  newState,
				})
				for _, pfx := range prefixes {
					delete(model, ppKey{pIdx, pfx})
				}
			}

			// Replay emitted Changes and verify adjacent-set and timestamp invariants.
			pfxOrder := r.Prefixes()
			idOf := make(map[netip.Prefix]int, len(pfxOrder))
			for id, p := range pfxOrder {
				idOf[p] = id
			}
			prevResetID := -1
			for _, c := range emitted {
				if c.T != curT {
					rt.Fatalf("event %d: Change.T = %d, want %d", ev, c.T, curT)
				}
				if hasChanged[c.Prefix] && replayed[c.Prefix] == c.Set {
					rt.Fatalf("event %d: consecutive Changes for %v carry same Set %d", ev, c.Prefix, c.Set)
				}
				if !hasChanged[c.Prefix] && c.Set == 0 {
					rt.Fatalf("event %d: first Change for %v has Set 0", ev, c.Prefix)
				}
				if kind == 9 { // reset must emit in ascending prefix-id order
					id := idOf[c.Prefix]
					if id <= prevResetID {
						rt.Fatalf("event %d: reset order violated (%d <= %d)", ev, id, prevResetID)
					}
					prevResetID = id
				}
				hasChanged[c.Prefix] = true
				replayed[c.Prefix] = c.Set
				replayedPeers[c.Prefix] = c.PeersSeen
			}

			// Verify every prefix's replayed union matches the model from scratch.
			for _, pfx := range prefixes {
				var want []uint32
				for pi := range peers {
					if o := model[ppKey{pi, pfx}]; o != 0 && !slices.Contains(want, o) {
						want = append(want, o)
					}
				}
				slices.Sort(want)

				got := in.Set(replayed[pfx])
				if !slices.Equal(got, want) {
					rt.Fatalf("event %d prefix %v: replayed %v != model %v", ev, pfx, got, want)
				}
				if curSet, curPS, ok := r.Current(pfx); ok {
					if curSet != replayed[pfx] || curPS != replayedPeers[pfx] {
						rt.Fatalf("event %d prefix %v: Current=(%d,%d) != replayed=(%d,%d)",
							ev, pfx, curSet, curPS, replayed[pfx], replayedPeers[pfx])
					}
				} else if len(want) != 0 || replayed[pfx] != 0 {
					rt.Fatalf("event %d prefix %v: Current missing, want %v", ev, pfx, want)
				}
			}
		}
	})
}
