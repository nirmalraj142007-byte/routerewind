package detect

import (
	"cmp"
	"math"
	"net/netip"
	"slices"
)

// SpreadInput is one conflict for a SpreadTracker: the child prefix, the
// conflict's Start (Unix seconds), its new origins (NewOrigins) and the
// ancestor's origins.
type SpreadInput struct {
	Child netip.Prefix
	Start int64
	New   []uint32
	Anc   []uint32
}

// SpreadResult is what a SpreadTracker finds for one conflict, per window
// (Spread30, Spread60, Spread120).
type SpreadResult struct {
	// Spread: peers whose route to the child had a new origin.
	Spread [nSpread]uint8
	// Related: one of those routes had an AS path through one of the
	// ancestor's origins (v2.1).
	Related [nSpread]bool
	// Linked: Related, or by Start+W some route of a selected peer, for any
	// prefix, was originated by a new origin with an ancestor origin on its
	// AS path, or by an ancestor origin with a new origin on its path: one
	// of the two networks carries the other's routes (v2.2).
	Linked [nSpread]bool
}

// SpreadTracker computes V2.Spread and V2.Related by replaying the selected
// peers' routes: for each conflict, the peers whose route to the child had a
// new origin at the end of the second Start, or got one by an announcement
// at a time in (Start, Start+120], and whether one of those routes' AS paths
// went through an ancestor origin; and, for Linked, which pairs of the
// conflicts' new and ancestor origins appeared on each other's routes (any
// prefix) and when. The index keeps only the union of origins
// and a peer count at each change, so this replays the raw table dump and
// updates.
//
// Feed it the first table dump with Seed, then every update and session
// change in time order with Observe and PeerDown, then call Result. Times
// may go backwards by a little (MRT records are not strictly ordered); a
// time before the last one is taken as the last one, as the reducer does.
// Not safe for concurrent use.
type SpreadTracker struct {
	peers  int
	byPfx  map[netip.Prefix]*spreadPrefix
	inputs []SpreadInput
	first  [][]int64 // [conflict][peer] seconds after Start the peer first carried a new origin, -1 never
	rel    [][]int64 // the same for a route with a new origin and a path through an ancestor origin
	last   int64
	// asn: the new and ancestor origins of the inputs; pairs[{x, y}]: the
	// first time a route originated by x had y on its AS path (math.MinInt64
	// for the table dump), for x and y in asn.
	asn   map[uint32]bool
	pairs map[[2]uint32]int64
}

type spreadPrefix struct {
	origin []uint32   // [peer], 0 = no route
	path   [][]uint32 // [peer] the route's AS path
	cs     []int      // conflicts of this child, by Start
	next   int        // cs[:next] are activated (their Start has passed)
}

// NewSpreadTracker tracks the conflicts in in for a collector with peers
// selected peers (slots 0 to peers-1).
func NewSpreadTracker(in []SpreadInput, peers int) *SpreadTracker {
	t := &SpreadTracker{peers: peers, byPfx: make(map[netip.Prefix]*spreadPrefix), inputs: in,
		first: make([][]int64, len(in)), rel: make([][]int64, len(in)),
		asn: make(map[uint32]bool), pairs: make(map[[2]uint32]int64)}
	never := func() []int64 {
		f := make([]int64, peers)
		for k := range f {
			f[k] = -1
		}
		return f
	}
	for i, c := range in {
		p := t.byPfx[c.Child]
		if p == nil {
			p = &spreadPrefix{origin: make([]uint32, peers), path: make([][]uint32, peers)}
			t.byPfx[c.Child] = p
		}
		p.cs = append(p.cs, i)
		t.first[i], t.rel[i] = never(), never()
		for _, a := range c.New {
			t.asn[a] = true
		}
		for _, a := range c.Anc {
			t.asn[a] = true
		}
	}
	for _, p := range t.byPfx {
		slices.SortStableFunc(p.cs, func(a, b int) int { return cmp.Compare(in[a].Start, in[b].Start) })
	}
	return t
}

// Seed sets peer's route to p (its origin and AS path) from the first table
// dump, before any update. path is copied. Feed it every route of the
// selected peers, not only the conflicts' children: Linked uses them all.
func (t *SpreadTracker) Seed(peer int, p netip.Prefix, origin uint32, path []uint32) {
	if peer >= 0 && peer < t.peers {
		t.link(math.MinInt64, origin, path)
	}
	if s := t.byPfx[p]; s != nil && peer >= 0 && peer < t.peers {
		s.origin[peer] = origin
		s.path[peer] = append(s.path[peer][:0], path...)
	}
}

// Observe applies one announcement (origin != 0, with its AS path) or
// withdrawal (origin 0) of p by peer at time tm. path is copied.
func (t *SpreadTracker) Observe(tm int64, peer int, p netip.Prefix, origin uint32, path []uint32) {
	tm = t.clock(tm)
	if peer < 0 || peer >= t.peers {
		return
	}
	t.link(tm, origin, path)
	s := t.byPfx[p]
	if s == nil {
		return
	}
	t.activate(s, tm)
	s.origin[peer] = origin
	s.path[peer] = append(s.path[peer][:0], path...)
	if origin == 0 {
		return
	}
	maxW := SpreadSeconds(nSpread - 1)
	// Activated conflicts whose window is still open, latest first.
	for k := s.next - 1; k >= 0; k-- {
		i := s.cs[k]
		d := tm - t.inputs[i].Start
		if d > maxW {
			break
		}
		if !slices.Contains(t.inputs[i].New, origin) {
			continue
		}
		if t.first[i][peer] < 0 {
			t.first[i][peer] = d
		}
		if t.rel[i][peer] < 0 && throughAny(path, t.inputs[i].Anc) {
			t.rel[i][peer] = d
		}
	}
}

// link records, for a route originated by origin (0: none) with path, the
// first time of each pair (origin, an AS on path) of tracked ASNs.
func (t *SpreadTracker) link(tm int64, origin uint32, path []uint32) {
	if origin == 0 || !t.asn[origin] {
		return
	}
	for _, a := range path {
		if a == origin || !t.asn[a] {
			continue
		}
		k := [2]uint32{origin, a}
		if old, ok := t.pairs[k]; !ok || tm < old {
			t.pairs[k] = tm
		}
	}
}

// linkedBy returns the first time a route of one of xs had one of ys on its
// path, or one of ys had one of xs (math.MaxInt64 if never).
func (t *SpreadTracker) linkedBy(xs, ys []uint32) int64 {
	first := int64(math.MaxInt64)
	for _, x := range xs {
		for _, y := range ys {
			for _, k := range [2][2]uint32{{x, y}, {y, x}} {
				if tm, ok := t.pairs[k]; ok {
					first = min(first, tm)
				}
			}
		}
	}
	return first
}

// throughAny reports whether path contains one of asns.
func throughAny(path, asns []uint32) bool {
	for _, a := range path {
		if slices.Contains(asns, a) {
			return true
		}
	}
	return false
}

// PeerDown withdraws every route of peer at time tm (its session left
// Established).
func (t *SpreadTracker) PeerDown(tm int64, peer int) {
	tm = t.clock(tm)
	if peer < 0 || peer >= t.peers {
		return
	}
	for _, s := range t.byPfx {
		if s.origin[peer] != 0 {
			t.activate(s, tm)
			s.origin[peer] = 0
			s.path[peer] = s.path[peer][:0]
		}
	}
}

// Result returns each conflict's result, in input order. Conflicts whose
// Start never passed are activated with the final routes.
func (t *SpreadTracker) Result() []SpreadResult {
	for _, s := range t.byPfx {
		t.activate(s, t.last+1<<40)
	}
	out := make([]SpreadResult, len(t.inputs))
	for i, c := range t.inputs {
		linked := t.linkedBy(c.New, c.Anc)
		for w := range nSpread {
			out[i].Linked[w] = linked <= c.Start+SpreadSeconds(w)
		}
		for peer := range t.peers {
			for w := range nSpread {
				if d := t.first[i][peer]; d >= 0 && d <= SpreadSeconds(w) {
					out[i].Spread[w]++
				}
				if d := t.rel[i][peer]; d >= 0 && d <= SpreadSeconds(w) {
					out[i].Related[w] = true
					out[i].Linked[w] = true
				}
			}
		}
	}
	return out
}

func (t *SpreadTracker) clock(tm int64) int64 {
	t.last = max(t.last, tm)
	return t.last
}

// activate starts every conflict of s whose Start is before tm: the peers
// whose route then has a new origin carried it from Start (offset 0). The
// routes are those at the end of the second Start, since every record
// stamped at or before Start has been applied.
func (t *SpreadTracker) activate(s *spreadPrefix, tm int64) {
	for ; s.next < len(s.cs); s.next++ {
		i := s.cs[s.next]
		if t.inputs[i].Start >= tm {
			return
		}
		for peer, o := range s.origin {
			if o != 0 && slices.Contains(t.inputs[i].New, o) {
				t.first[i][peer] = 0
				if throughAny(s.path[peer], t.inputs[i].Anc) {
					t.rel[i][peer] = 0
				}
			}
		}
	}
}

// AtStart returns, per conflict in input order, the peers that carried a new
// origin at the end of the second Start. Call it after Result.
func (t *SpreadTracker) AtStart() []uint8 {
	out := make([]uint8, len(t.first))
	for i, f := range t.first {
		for _, d := range f {
			if d == 0 {
				out[i]++
			}
		}
	}
	return out
}
