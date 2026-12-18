package detect

import (
	"context"
	"math"
	"net/netip"
	"slices"
	"strconv"
	"testing"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
)

func TestRankV2(t *testing.T) {
	cs := []Conflict{
		{Child: 1, Start: 100}, // a: unrelated, novel, spread 6
		{Child: 2, Start: 100}, // b: related (customer route), novel, spread 32
		{Child: 3, Start: 150}, // c: unrelated, not novel, spread 32
		{Child: 4, Start: 50},  // d: ties a except earlier
		{Child: 5, Start: 0},   // e: began at the window start: dropped
		{Child: 6, Start: 200}, // f: unrelated, novel, spread 9; related only at 120 s
	}
	f := []V2{
		{Novel: true, Spread: [3]uint8{1, 6, 6}},
		{Novel: true, Spread: [3]uint8{32, 32, 32}, Linked: [3]bool{true, true, true}},
		{Novel: false, Spread: [3]uint8{32, 32, 32}},
		{Novel: true, Spread: [3]uint8{6, 6, 7}},
		{Novel: true, Spread: [3]uint8{32, 32, 32}},
		{Novel: true, Spread: [3]uint8{2, 9, 9}, Linked: [3]bool{false, false, true}},
	}
	ids := func(rs []RankedV2) []int32 {
		var out []int32
		for _, r := range rs {
			out = append(out, r.C.Child)
		}
		return out
	}
	// 60 s: unrelated novel f (9), d (6, earlier), a (6); unrelated not novel c; related b.
	if got, want := ids(RankV2(cs, f, 0, Spread60)), []int32{6, 4, 1, 3, 2}; !slices.Equal(got, want) {
		t.Fatalf("RankV2 60 s = %v, want %v", got, want)
	}
	// 120 s: f is related now: after c, before b by spread (9 < 32? no: both related, b 32 first).
	if got, want := ids(RankV2(cs, f, 0, Spread120)), []int32{4, 1, 3, 2, 6}; !slices.Equal(got, want) {
		t.Fatalf("RankV2 120 s = %v, want %v", got, want)
	}
	// v2.1 reads Related, not Linked: with Related unset, b (32 peers) leads
	// the novel ones.
	if got, want := ids(RankV21(cs, f, 0, Spread60)), []int32{2, 6, 4, 1, 3}; !slices.Equal(got, want) {
		t.Fatalf("RankV21 60 s = %v, want %v", got, want)
	}
	for i := range f {
		f[i].Related, f[i].Linked = f[i].Linked, [3]bool{}
	}
	if got, want := ids(RankV21(cs, f, 0, Spread60)), []int32{6, 4, 1, 3, 2}; !slices.Equal(got, want) {
		t.Fatalf("RankV21 60 s with Related = %v, want %v", got, want)
	}
}

func TestRankV20(t *testing.T) {
	cs := []Conflict{
		{Child: 1, Start: 100, Addresses: 256},  // a: novel, spread60 6
		{Child: 2, Start: 100, Addresses: 256},  // b: not novel, spread60 32
		{Child: 3, Start: 150, Addresses: 1024}, // c: novel, spread60 6, more addresses than a
		{Child: 4, Start: 50, Addresses: 256},   // d: ties a except earlier
		{Child: 5, Start: 0, Addresses: 256},    // e: began at the window start: dropped
		{Child: 6, Start: 200, Addresses: 256},  // f: novel, spread60 9
	}
	f := []V2{
		{Novel: true, Spread: [3]uint8{1, 6, 6}},
		{Novel: false, Spread: [3]uint8{32, 32, 32}},
		{Novel: true, Spread: [3]uint8{6, 6, 6}},
		{Novel: true, Spread: [3]uint8{6, 6, 7}},
		{Novel: true, Spread: [3]uint8{32, 32, 32}},
		{Novel: true, Spread: [3]uint8{2, 9, 9}},
	}
	origC, origF := slices.Clone(cs), slices.Clone(f)
	ids := func(rs []RankedV2) []int32 {
		var out []int32
		for i, r := range rs {
			if r.Rank != i+1 {
				t.Fatalf("rank %d at %d", r.Rank, i)
			}
			out = append(out, r.C.Child)
		}
		return out
	}
	// 60 s: f (9); then 6 peers: c (1024 addresses), then d (earlier), a; b last (not novel).
	if got, want := ids(RankV20(cs, f, 0, Spread60)), []int32{6, 3, 4, 1, 2}; !slices.Equal(got, want) {
		t.Fatalf("RankV20 60 s = %v, want %v", got, want)
	}
	// 30 s: c and d (6), then f (2), a (1); c before d by addresses.
	if got, want := ids(RankV20(cs, f, 0, Spread30)), []int32{3, 4, 6, 1, 2}; !slices.Equal(got, want) {
		t.Fatalf("RankV20 30 s = %v, want %v", got, want)
	}
	if !slices.Equal(cs, origC) || !slices.Equal(f, origF) {
		t.Fatal("input modified")
	}
}

func TestNovelSmall(t *testing.T) {
	// 1 = {1}, 2 = {2}, 3 = {3}, 4 = {1, 3}
	sets := [][]uint32{nil, {1}, {2}, {3}, {1, 3}}
	ix := build(t, 0, 1000, sets,
		ann{"10.0.0.0/16", 0, 1, 1},   // ancestor, origin 1
		ann{"10.0.1.0/24", 10, 2, 1},  // origin 2 under the /16 from 10
		ann{"10.0.2.0/24", 100, 2, 1}, // a: origin 2 again: known under the /16
		ann{"10.0.3.0/24", 200, 3, 1}, // b: origin 3, new
		ann{"10.0.3.0/24", 300, 0, 0},
		ann{"10.0.3.0/24", 400, 3, 1}, // c: the same route back: 3 was seen at 200
		ann{"10.0.4.0/24", 500, 4, 1}, // d: {1, 3}, new origin 3 seen at 200
		ann{"11.0.0.0/16", 0, 1, 1},
		ann{"11.0.9.0/24", 600, 3, 1}, // e: origin 3, but under another /16: new there
	)
	cs, _, err := Detect(context.Background(), ix, 0, 1000, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for i, nv := range Novel(ix, cs, nil) {
		got[ix.Prefix(uint32(cs[i].Child)).String()+"@"+strconv.FormatInt(cs[i].Start, 10)] = nv //nolint:gosec // ids >= 0
	}
	want := map[string]bool{
		"10.0.1.0/24@10": true, "10.0.2.0/24@100": false, "10.0.3.0/24@200": true,
		"10.0.3.0/24@400": false, "10.0.4.0/24@500": false, "11.0.9.0/24@600": true,
	}
	if len(got) != len(want) {
		t.Fatalf("Novel = %v, want %v", got, want)
	}
	for k, v := range want {
		if g, ok := got[k]; !ok || g != v {
			t.Fatalf("Novel = %v, want %v", got, want)
		}
	}

	// A lookback that saw origin 2 under 10.0.0.0/16 (on a /24 inside it)
	// and origin 3 under 11.0.0.0/8 (outside the /16 at 11.0.0.0, so not
	// inside it): 10.0.1.0/24@10 is no longer novel, 11.0.9.0/24@600 still is.
	h := NewHistory()
	h.Add(netip.MustParsePrefix("10.0.200.0/24"), 2)
	h.Add(netip.MustParsePrefix("11.0.0.0/8"), 3)
	h.Seal()
	nv := Novel(ix, cs, h)
	for i, c := range cs {
		k := ix.Prefix(uint32(c.Child)).String() + "@" + strconv.FormatInt(c.Start, 10) //nolint:gosec // ids >= 0
		w := want[k]
		if k == "10.0.1.0/24@10" {
			w = false
		}
		if nv[i] != w {
			t.Fatalf("Novel with history: %s = %v, want %v", k, nv[i], w)
		}
	}
}

func TestHistorySeenUnder(t *testing.T) {
	h := NewHistory()
	h.Add(netip.MustParsePrefix("10.0.0.0/8"), 1)
	h.Add(netip.MustParsePrefix("10.1.2.0/24"), 2)
	h.Add(netip.MustParsePrefix("10.1.2.0/23"), 3) // masked to 10.1.2.0/23
	h.Add(netip.MustParsePrefix("10.1.2.0/24"), 0) // a withdrawal: ignored
	h.Seal()
	for _, tc := range []struct {
		anc    string
		origin uint32
		want   bool
	}{
		{"10.0.0.0/8", 1, true},   // the prefix itself
		{"10.1.0.0/16", 1, false}, // a /8 is not inside a /16
		{"10.1.0.0/16", 2, true},  // a /24 inside
		{"10.1.2.0/24", 2, true},
		{"10.1.3.0/24", 2, false},
		{"10.1.2.0/24", 3, false}, // the /23 is not inside the /24
		{"0.0.0.0/0", 3, true},
		{"10.1.2.0/24", 0, false},
		{"2001:db8::/32", 2, false},
	} {
		if got := h.SeenUnder(netip.MustParsePrefix(tc.anc), tc.origin); got != tc.want {
			t.Errorf("SeenUnder(%s, %d) = %v, want %v", tc.anc, tc.origin, got, tc.want)
		}
	}
	if h.Len() != 3 {
		t.Errorf("Len = %d, want 3", h.Len())
	}
}

// TestProp_HistoryMatchesBrute checks SeenUnder against netip containment
// over every recorded pair.
func TestProp_HistoryMatchesBrute(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		pfx := func(label string) netip.Prefix {
			b, c := rapid.ByteRange(0, 3).Draw(t, label+"b"), rapid.ByteRange(0, 3).Draw(t, label+"c")
			a := netip.AddrFrom4([4]byte{10, b, c, 0})
			return netip.PrefixFrom(a, rapid.IntRange(8, 24).Draw(t, label+"bits")).Masked()
		}
		type pair struct {
			p netip.Prefix
			o uint32
		}
		var pairs []pair
		h := NewHistory()
		for range rapid.IntRange(0, 20).Draw(t, "n") {
			pr := pair{pfx("p"), uint32(rapid.IntRange(1, 3).Draw(t, "o"))} //nolint:gosec // small
			pairs = append(pairs, pr)
			h.Add(pr.p, pr.o)
		}
		h.Seal()
		for range 20 {
			anc, o := pfx("q"), uint32(rapid.IntRange(1, 3).Draw(t, "qo")) //nolint:gosec // small
			want := false
			for _, pr := range pairs {
				if pr.o == o && pr.p.Bits() >= anc.Bits() && anc.Contains(pr.p.Addr()) {
					want = true
				}
			}
			if got := h.SeenUnder(anc, o); got != want {
				t.Fatalf("SeenUnder(%s, %d) = %v, brute force %v (pairs %v)", anc, o, got, want, pairs)
			}
		}
	})
}

// TestProp_NovelMatchesBrute checks Novel against a brute force over the raw
// change stream and netip containment: a conflict is novel when one of its
// new origins is in no set announced, before its Start, by its ancestor or
// a prefix the ancestor contains.
func TestProp_NovelMatchesBrute(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		f := forests().Draw(t, "forest")
		ix, err := index.Build(f.Base, f.End, f.Changes, f.Sets, nil)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		cs, _, err := Detect(context.Background(), ix, f.Base, f.End, Options{})
		if err != nil {
			t.Fatal(err)
		}
		// A random lookback: prefixes around the forest's, origins from its sets.
		h := NewHistory()
		type pair struct {
			p netip.Prefix
			o uint32
		}
		var hist []pair
		if len(f.Changes) > 0 {
			for range rapid.IntRange(0, 6).Draw(t, "hist") {
				ch := f.Changes[rapid.IntRange(0, len(f.Changes)-1).Draw(t, "hc")]
				bits := rapid.IntRange(0, ch.Prefix.Addr().BitLen()).Draw(t, "hbits")
				set := f.Sets[f.Changes[rapid.IntRange(0, len(f.Changes)-1).Draw(t, "hs")].Set]
				if len(set) == 0 {
					continue
				}
				pr := pair{netip.PrefixFrom(ch.Prefix.Addr(), bits).Masked(), set[rapid.IntRange(0, len(set)-1).Draw(t, "ho")]}
				hist = append(hist, pr)
				h.Add(pr.p, pr.o)
			}
		}
		h.Seal()
		got, gotH := Novel(ix, cs, nil), Novel(ix, cs, h)
		for i, c := range cs {
			anc := ix.Prefix(uint32(c.Ancestor)) //nolint:gosec // ids >= 0
			want := false
			for _, o := range NewOrigins(ix, c) {
				seen := false
				for _, ch := range f.Changes {
					p := ch.Prefix
					if int64(ch.T) < c.Start && p.Addr().Is4() == anc.Addr().Is4() && p.Bits() >= anc.Bits() &&
						anc.Contains(p.Addr()) && slices.Contains(f.Sets[ch.Set], o) {
						seen = true
						break
					}
				}
				if !seen {
					want = true
					break
				}
			}
			if got[i] != want {
				t.Fatalf("conflict %+v (ancestor %s, new %v): Novel %v, brute force %v", c, anc, NewOrigins(ix, c), got[i], want)
			}
			wantH := false
			for _, o := range NewOrigins(ix, c) {
				seen := false
				for _, ch := range f.Changes {
					p := ch.Prefix
					if int64(ch.T) < c.Start && p.Addr().Is4() == anc.Addr().Is4() && p.Bits() >= anc.Bits() &&
						anc.Contains(p.Addr()) && slices.Contains(f.Sets[ch.Set], o) {
						seen = true
					}
				}
				for _, pr := range hist {
					if pr.o == o && pr.p.Addr().Is4() == anc.Addr().Is4() && pr.p.Bits() >= anc.Bits() && anc.Contains(pr.p.Addr()) {
						seen = true
					}
				}
				if !seen {
					wantH = true
					break
				}
			}
			if gotH[i] != wantH {
				t.Fatalf("conflict %+v (ancestor %s, new %v, history %v): Novel %v, brute force %v", c, anc, NewOrigins(ix, c), hist, gotH[i], wantH)
			}
		}
	})
}

func TestSpreadTracker(t *testing.T) {
	p := netip.MustParsePrefix("205.251.192.0/24")
	q := netip.MustParsePrefix("205.251.193.0/24")
	r := netip.MustParsePrefix("192.0.2.0/24") // not a conflict's child
	in := []SpreadInput{
		{Child: p, Start: 1000, New: []uint32{10297}, Anc: []uint32{16509}},
		{Child: q, Start: 1000, New: []uint32{10297}, Anc: []uint32{16509}},
		{Child: p, Start: 5000, New: []uint32{64500}, Anc: []uint32{16509}}, // never seen with 64500
		{Child: q, Start: 1000, New: []uint32{4200000000}, Anc: []uint32{16509}},
	}
	hop := []uint32{6939, 10297}   // the hijack's path
	cust := []uint32{16509, 10297} // a path through the ancestor's origin
	tr := NewSpreadTracker(in, 6)
	tr.Seed(5, p, 16509, []uint32{3356, 16509})       // an old route: not a new origin
	tr.Seed(9, r, 64500, []uint32{16509, 64500})      // a peer that is not selected: ignored
	tr.Seed(3, r, 16509, []uint32{4200000000, 16509}) // 4200000000 transits 16509 from the dump
	tr.Observe(999, 0, q, 10297, hop)                 // q before its Start: carried at Start
	tr.Observe(1000, 0, p, 10297, hop)                // p at Start
	tr.Observe(1001, 1, p, 10297, hop)                // 1 s
	tr.Observe(1001, 1, q, 10297, hop)                // q: 1 s
	tr.PeerDown(1002, 0)                              // peer 0 drops everything; already counted for both
	tr.Observe(1003, 0, q, 10297, hop)                // back: already counted
	tr.Observe(1010, 2, q, 4200000000, hop)
	tr.Observe(1030, 2, p, 10297, hop)                    // 30 s: in all three windows
	tr.Observe(1031, 3, p, 10297, hop)                    // 31 s: 60 and 120
	tr.Observe(1038, 4, p, 10297, hop)                    // 38 s
	tr.Observe(1040, 1, p, 0, nil)                        // a withdrawal does not undo peer 1
	tr.Observe(1061, 5, p, 10297, cust)                   // 61 s: 120 only, and related // 61 s: 120 only
	tr.Observe(1200, 1, p, 10297, hop)                    // 200 s: outside every window
	tr.Observe(1300, 9, r, 64500, []uint32{16509, 64500}) // not selected: ignored
	// 64500 is a customer of 16509, seen on another prefix: 16509 on the path
	// of a 64500 route at 5031 (inside 60 s of conflict 3's Start, not 30 s).
	tr.Observe(5031, 2, r, 64500, []uint32{3356, 16509, 64500})
	got := tr.Result()
	want := []SpreadResult{
		{Spread: [3]uint8{3, 5, 6}, Related: [3]bool{false, false, true}, Linked: [3]bool{false, false, true}},
		{Spread: [3]uint8{2, 2, 2}, Linked: [3]bool{false, false, true}}, // the 1061 route links 10297 and 16509
		{Linked: [3]bool{false, true, true}},
		{Spread: [3]uint8{1, 1, 1}, Linked: [3]bool{true, true, true}},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Result = %+v, want %+v", got, want)
	}
}

// TestProp_SpreadMatchesBrute replays random peer streams and checks the
// tracker against the definition, computed per conflict and peer by
// replaying the stream from the start. New origins are 1-3 and ancestor
// origins 100-103; a route's path is [transit, origin] and both are drawn
// from both ranges, so a new origin can carry an ancestor origin's routes
// and the other way round.
func TestProp_SpreadMatchesBrute(t *testing.T) {
	type ev struct {
		t      int64
		peer   int
		p      int // prefix index; -1: the peer's session went down
		origin uint32
		via    uint32 // the one transit AS on the path
	}
	rapid.Check(t, func(t *rapid.T) {
		pfx := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24"), netip.MustParsePrefix("10.0.1.0/24"), netip.MustParsePrefix("10.0.2.0/24")}
		peers := rapid.IntRange(1, 5).Draw(t, "peers")
		origins := []uint32{0, 1, 2, 3, 100, 101} // 0: no route
		transits := []uint32{1, 2, 100, 101, 102, 103}
		seed := make([][]uint32, peers)
		seedVia := make([][]uint32, peers)
		for k := range seed {
			seed[k] = make([]uint32, len(pfx))
			seedVia[k] = make([]uint32, len(pfx))
			for j := range pfx {
				seed[k][j] = rapid.SampledFrom(origins).Draw(t, "seed")
				seedVia[k][j] = rapid.SampledFrom(transits).Draw(t, "seed via")
			}
		}
		path := func(via, origin uint32) []uint32 {
			if origin == 0 {
				return nil
			}
			return []uint32{via, origin}
		}
		var evs []ev
		now := int64(0)
		for range rapid.IntRange(0, 80).Draw(t, "n") {
			now += rapid.SampledFrom([]int64{0, 1, 5, 29, 30, 31, 59, 60, 61, 119, 120, 121}).Draw(t, "dt")
			e := ev{t: now, peer: rapid.IntRange(0, peers-1).Draw(t, "peer"), p: rapid.IntRange(-1, len(pfx)-1).Draw(t, "p")}
			if e.p >= 0 {
				e.origin = rapid.SampledFrom(origins).Draw(t, "origin")
				e.via = rapid.SampledFrom(transits).Draw(t, "via")
			}
			evs = append(evs, e)
		}
		var in []SpreadInput
		for range rapid.IntRange(0, 6).Draw(t, "conflicts") {
			in = append(in, SpreadInput{
				Child: pfx[rapid.IntRange(0, len(pfx)-1).Draw(t, "child")],
				Start: rapid.Int64Range(0, now+1).Draw(t, "start"),
				New:   []uint32{uint32(rapid.IntRange(1, 3).Draw(t, "new"))},     //nolint:gosec // small
				Anc:   []uint32{uint32(rapid.IntRange(100, 103).Draw(t, "anc"))}, //nolint:gosec // small
			})
		}

		tr := NewSpreadTracker(in, peers)
		for k := range seed {
			for j, o := range seed[k] {
				tr.Seed(k, pfx[j], o, path(seedVia[k][j], o))
			}
		}
		for _, e := range evs {
			if e.p < 0 {
				tr.PeerDown(e.t, e.peer)
			} else {
				tr.Observe(e.t, e.peer, pfx[e.p], e.origin, path(e.via, e.origin))
			}
		}
		got := tr.Result()

		// links: does a route originated by o with transit v link c's
		// new and ancestor origins?
		links := func(c SpreadInput, o, v uint32) bool {
			return o != 0 && (slices.Contains(c.New, o) && slices.Contains(c.Anc, v) ||
				slices.Contains(c.Anc, o) && slices.Contains(c.New, v))
		}
		for i, c := range in {
			j := slices.Index(pfx, c.Child)
			var want SpreadResult
			linkAt := int64(math.MaxInt64) // first linking route, any prefix
			for k := range seed {
				for jj := range pfx {
					if links(c, seed[k][jj], seedVia[k][jj]) {
						linkAt = math.MinInt64
					}
				}
			}
			for _, e := range evs {
				if e.p >= 0 && links(c, e.origin, e.via) {
					linkAt = min(linkAt, e.t)
				}
			}
			for w := range nSpread {
				want.Linked[w] = linkAt <= c.Start+SpreadSeconds(w)
			}
			for k := range peers {
				state, via := seed[k][j], seedVia[k][j]
				d, rd := int64(-1), int64(-1) // first carrying a new origin; first doing so through Anc
				for _, e := range evs {
					if e.peer != k || (e.p >= 0 && e.p != j) {
						continue
					}
					if e.t <= c.Start {
						state, via = e.origin, e.via // a session drop has origin 0
						continue
					}
					if e.p < 0 || e.t-c.Start > 120 || !slices.Contains(c.New, e.origin) {
						continue
					}
					if d < 0 {
						d = e.t - c.Start
					}
					if rd < 0 && slices.Contains(c.Anc, e.via) {
						rd = e.t - c.Start
					}
				}
				if state != 0 && slices.Contains(c.New, state) {
					d = 0
					if slices.Contains(c.Anc, via) {
						rd = 0
					}
				}
				for w := range nSpread {
					if d >= 0 && d <= SpreadSeconds(w) {
						want.Spread[w]++
					}
					if rd >= 0 && rd <= SpreadSeconds(w) {
						want.Related[w] = true
						want.Linked[w] = true
					}
				}
			}
			if got[i] != want {
				t.Fatalf("conflict %d %+v: tracker %v, brute force %v", i, c, got[i], want)
			}
			if g := got[i].Spread; g[0] > g[1] || g[1] > g[2] || int(g[2]) > peers {
				t.Fatalf("conflict %d: spreads %v not monotone in the window or above %d peers", i, g, peers)
			}
		}
	})
}

func TestRankV23Outside(t *testing.T) {
	cs := []Conflict{{Child: 1, Start: 10}, {Child: 2, Start: 20}, {Child: 3, Start: 30}}
	f := []V2{
		{Novel: true, Spread: [3]uint8{32, 32, 32}, Outside: true}, // related by CAIDA only
		{Novel: true, Spread: [3]uint8{6, 6, 6}},
		{Novel: true, Spread: [3]uint8{9, 9, 9}, Linked: [3]bool{true, true, true}},
	}
	ids := func(rs []RankedV2) []int32 {
		var out []int32
		for _, r := range rs {
			out = append(out, r.C.Child)
		}
		return out
	}
	if got, want := ids(RankV2(cs, f, 0, Spread60)), []int32{2, 1, 3}; !slices.Equal(got, want) {
		t.Fatalf("v2.3 = %v, want %v (Outside and Linked both related; then spread)", got, want)
	}
	if got, want := ids(RankV22(cs, f, 0, Spread60)), []int32{1, 2, 3}; !slices.Equal(got, want) {
		t.Fatalf("v2.2 = %v, want %v (Outside ignored)", got, want)
	}
}

func TestRelations(t *testing.T) {
	var zero Relations
	if zero.Related(1, 2) || zero.RelatedAny([]uint32{1}, []uint32{2}) {
		t.Fatal("zero Relations relates")
	}
	var r Relations
	r.AddP2C(3356, 10297)
	r.SetOrg(16509, "AMAZON-4-ARIN")
	r.SetOrg(14618, "AMAZO-4-ARIN")
	r.SetOrg(7224, "AMAZON-4-ARIN")
	r.SetOrg(10297, "")
	for _, tc := range []struct {
		a, b uint32
		want bool
	}{
		{3356, 10297, true}, {10297, 3356, true}, // either direction
		{16509, 7224, true},   // same organisation
		{16509, 14618, false}, // different org ids, as CAIDA has them
		{10297, 64500, false}, // empty org ids never match
		{16509, 16509, false},
	} {
		if got := r.Related(tc.a, tc.b); got != tc.want {
			t.Errorf("Related(%d, %d) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
	if !r.RelatedAny([]uint32{1, 10297}, []uint32{3356}) || r.Links() != 1 || r.Orgs() != 4 {
		t.Fatal("RelatedAny or counts wrong")
	}
}
