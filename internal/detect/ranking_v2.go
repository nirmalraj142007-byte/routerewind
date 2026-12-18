package detect

// Ranking v2 (Phase 17B, DRAFT: not pre-registered, not approved).
//
// DDR-13 (ranking.go, frozen) ranks by PeersSeen, the peers that carried the
// child's origin set at the conflict's first second. The 2018 Route 53
// hijack began at one peer and reached six within 38 s, so it ranked 2,585
// of 2,866. A collector's peers learn a new route over tens of seconds, not
// at one instant: eBGP rate-limits advertisements per destination
// (MinRouteAdvertisementIntervalTimer, suggested 30 s, RFC 4271 §9.2.1.1 and
// §10), and ARTEMIS (Sermpezis et al. 2018, §7.2) saw about half of the
// monitors that eventually carry a hijacked route get it within 10 s, the
// rest later. v2 replaces the first-second count with a count over a window
// and adds two signals from published detectors. v2.3, the three signals in
// priority order (the design log, results/raw/detector/design-log.md, keeps
// v2.0 to v2.2 and their results):
//
//  1. Unrelated. No new origin is related to an ancestor origin, where two
//     origins are related when (a) the v2.2 path rule below says so, or (b)
//     CAIDA's AS Relationships (serial-1) list one as the other's provider,
//     or (c) CAIDA's AS Organizations put both in one organisation. Each
//     CAIDA source is the latest snapshot published before the window, or
//     absent when there is none (Relations). Cloudflare (2023) uses AS
//     relationships and siblings this way; Cho et al. (TMA 2019) drop
//     sibling events; Testart et al. (IMC 2019) use CAIDA AS-Rank to vet
//     their flagged ASes. The v2.2 path rule: by the end of the window
//     (Start+W), some route of a selected
//     peer, for any prefix, was originated by a new origin with one of the
//     ancestor's origins on its AS path, or by an ancestor origin with a new
//     origin on its path. Cloudflare's detector (2023) counts AS
//     relationships and siblings as evidence against a hijack, and says "if
//     the new AS path still goes through the old origin, it's probably not a
//     hijack"; Cho et al. (TMA 2019) drop events between sibling ASes as
//     likely traffic engineering. One network carrying the other's routes is
//     a relationship seen in the collector's own paths (transit, a customer
//     or a sibling). v2.1 looked only at the routes to the conflict's child.
//  2. Novel. The conflict's new origins are the child's origins that the
//     ancestor lacks. The conflict is novel when at least one of them was
//     never seen, before the conflict began, in any origin set of the
//     ancestor or of any prefix under it: neither in the scan (back to its
//     first table dump) nor in a fixed lookback before the window (History,
//     3 days for every window, DDR-14). A known origin under the same covering prefix is an existing
//     relationship (multihoming, a flap of the same route); a hijacker is an
//     origin the prefix has not had. PHAS (Lad et al. 2006, §4.2-4.3) alarms
//     only when an origin joins a prefix's origin set, and keeps recently
//     seen origins in the set so that flaps do not re-alarm.
//  3. Spread(W), W = 60 s (30 s and 120 s reported). The selected peers that
//     carried the child with a new origin at any time in [Start, Start+W].
//     Visibility over the collector's peers is how published work measures
//     a hijack's reach: ARTEMIS counts polluted monitors, Testart et al.
//     2019 normalise visibility by the peers available and drop announcements
//     seen by very few peers as local traffic engineering.
//
// Then Start, Child, Ancestor ascending (deterministic ties). Only conflicts
// that began inside the window are ranked. No constant here was fitted to an
// incident: W is two MRAI intervals (30 s, RFC 4271), and the reports at 30 s
// and 120 s show how much the result depends on it. Unrelated is computed
// over the same window as Spread.

import (
	"cmp"
	"slices"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
)

// Spread window indexes into V2.Spread.
const (
	Spread30  = iota // one MRAI interval
	Spread60         // two: the primary window
	Spread120        // four
	nSpread
)

// SpreadSeconds returns the length of spread window w (Spread30, Spread60,
// Spread120) in seconds.
func SpreadSeconds(w int) int64 { return [nSpread]int64{30, 60, 120}[w] }

// V2 holds the v2 signals of one conflict.
type V2 struct {
	Novel   bool
	Spread  [nSpread]uint8 // selected peers carrying a new origin within each window
	Related [nSpread]bool  // one of those routes went through an ancestor origin (v2.1)
	Linked  [nSpread]bool  // Related, or a route of either origin went through the other (v2.2)
	Outside bool           // a new and an ancestor origin are Related in the CAIDA sources (v2.3)
}

// RankedV2 is a conflict, its signals and its v2 rank (1 for the first).
type RankedV2 struct {
	Rank int
	C    Conflict
	F    V2
}

// RankV2 ranks the conflicts that began inside the window (Start >
// windowStart) by v2.3: unrelated first (neither Linked[w] nor Outside),
// then novel first, then Spread[w] descending, then Start, Child and
// Ancestor ascending. f[i] belongs to cs[i]. Neither slice is modified.
func RankV2(cs []Conflict, f []V2, windowStart int64, w int) []RankedV2 {
	return rankV2(cs, f, windowStart, func(a, b V2) int {
		if c := cmpTrueLast(a.Linked[w] || a.Outside, b.Linked[w] || b.Outside); c != 0 {
			return c
		}
		if c := cmpTrueLast(!a.Novel, !b.Novel); c != 0 {
			return c
		}
		return cmp.Compare(b.Spread[w], a.Spread[w])
	})
}

// RankV22 is v2.2, kept for the design log: as RankV2 without Outside.
func RankV22(cs []Conflict, f []V2, windowStart int64, w int) []RankedV2 {
	return rankV2(cs, f, windowStart, func(a, b V2) int {
		if c := cmpTrueLast(a.Linked[w], b.Linked[w]); c != 0 {
			return c
		}
		if c := cmpTrueLast(!a.Novel, !b.Novel); c != 0 {
			return c
		}
		return cmp.Compare(b.Spread[w], a.Spread[w])
	})
}

// RankV21 is v2.1, kept for the design log: as RankV2 with Related[w] (the
// child's own routes only) in place of Linked[w].
func RankV21(cs []Conflict, f []V2, windowStart int64, w int) []RankedV2 {
	return rankV2(cs, f, windowStart, func(a, b V2) int {
		if c := cmpTrueLast(a.Related[w], b.Related[w]); c != 0 {
			return c
		}
		if c := cmpTrueLast(!a.Novel, !b.Novel); c != 0 {
			return c
		}
		return cmp.Compare(b.Spread[w], a.Spread[w])
	})
}

// RankV20 is v2.0, the first design, kept for the design log: novel first,
// Spread[w] descending, Addresses descending, then Start, Child, Ancestor.
func RankV20(cs []Conflict, f []V2, windowStart int64, w int) []RankedV2 {
	return rankV2(cs, f, windowStart, func(a, b V2) int {
		if c := cmpTrueLast(!a.Novel, !b.Novel); c != 0 {
			return c
		}
		return cmp.Compare(b.Spread[w], a.Spread[w])
	}, func(a, b Conflict) int { return cmp.Compare(b.Addresses, a.Addresses) })
}

// cmpTrueLast orders false before true.
func cmpTrueLast(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	default:
		return -1
	}
}

func rankV2(cs []Conflict, f []V2, windowStart int64, key func(a, b V2) int, more ...func(a, b Conflict) int) []RankedV2 {
	out := make([]RankedV2, 0, len(cs))
	for i, c := range cs {
		if c.Start > windowStart {
			out = append(out, RankedV2{C: c, F: f[i]})
		}
	}
	slices.SortFunc(out, func(a, b RankedV2) int {
		if c := key(a.F, b.F); c != 0 {
			return c
		}
		for _, m := range more {
			if c := m(a.C, b.C); c != 0 {
				return c
			}
		}
		if c := cmp.Compare(a.C.Start, b.C.Start); c != 0 {
			return c
		}
		if c := cmp.Compare(a.C.Child, b.C.Child); c != 0 {
			return c
		}
		return cmp.Compare(a.C.Ancestor, b.C.Ancestor)
	})
	for i := range out {
		out[i].Rank = i + 1
	}
	return out
}

// NewOrigins returns the ASNs of c's child origin set that its ancestor's
// set lacks.
func NewOrigins(ix *index.Index, c Conflict) []uint32 {
	child := ix.ASNs[ix.SetOff[c.ChildSet]:ix.SetOff[c.ChildSet+1]]
	anc := ix.ASNs[ix.SetOff[c.AncSet]:ix.SetOff[c.AncSet+1]]
	var out []uint32
	for _, a := range child {
		if _, found := slices.BinarySearch(anc, a); !found {
			out = append(out, a)
		}
	}
	return out
}

// Novel reports, for each conflict, whether one of its new origins had not
// been seen in any origin set of its ancestor's subtree (the ancestor and
// every prefix under it) at any time before the conflict's Start, nor (if h
// is not nil) under the ancestor's prefix in h, the lookback before the
// scan. The index's first events are its first table dump, so without h
// "before" reaches back to the scan's first RIB.
//
// Ids are in forest preorder, so a subtree is the id range [a, end[a]) and
// its events are one slice of ix.Ev. For each distinct ancestor the first
// time each ASN appears in that slice is computed once: O(events of the
// subtree x set size), then O(new origins) per conflict.
func Novel(ix *index.Index, cs []Conflict, h *History) []bool {
	n := len(ix.Prefixes)
	end := make([]int32, n) // end[a]: one past the last id of a's subtree
	for i := n - 1; i >= 0; i-- {
		end[i] = max(end[i], int32(i+1)) //nolint:gosec // ids fit int32
		if p := ix.Parent[i]; p >= 0 {
			end[p] = max(end[p], end[i])
		}
	}
	order := make([]int, len(cs))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int { return cmp.Compare(cs[a].Ancestor, cs[b].Ancestor) })

	out := make([]bool, len(cs))
	var first map[uint32]int64
	cur := int32(-1)
	for _, i := range order {
		c := cs[i]
		if c.Ancestor < 0 {
			continue
		}
		if c.Ancestor != cur {
			cur = c.Ancestor
			first = firstSeen(ix, ix.Off[cur], ix.Off[end[cur]])
		}
		for _, o := range NewOrigins(ix, c) {
			if t, ok := first[o]; (!ok || t >= c.Start) && (h == nil || !h.SeenUnder(ix.Prefix(uint32(cur)), o)) { //nolint:gosec // ids >= 0
				out[i] = true
				break
			}
		}
	}
	return out
}

// firstSeen maps each ASN in the sets of events ix.Ev[lo:hi] to the earliest
// of those events' times (Unix seconds).
func firstSeen(ix *index.Index, lo, hi uint32) map[uint32]int64 {
	m := make(map[uint32]int64)
	for _, e := range ix.Ev[lo:hi] {
		if e.Set == 0 {
			continue
		}
		t := ix.Base + int64(e.T)
		for _, a := range ix.ASNs[ix.SetOff[e.Set]:ix.SetOff[e.Set+1]] {
			if old, ok := m[a]; !ok || t < old {
				m[a] = t
			}
		}
	}
	return m
}
