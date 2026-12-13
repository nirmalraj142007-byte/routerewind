// Package detect finds origin conflicts between a prefix and its covering
// prefixes (blueprint §6, DDR-11) and ranks them (DDR-13).
//
// # Ranking (DDR-13), pre-registered
//
// This file is committed on its own, before the detector reads any 2018 data,
// so that the ranking cannot be tuned to the result of the blind run. Its
// rule, copied from blueprint §6:
//
// "Ranking (DDR-13, proposed, must be committed before the blind run). Keep
// only conflicts that begin inside the scanned window. Rank by peers that saw
// the child's conflicting origin (descending), then by addresses covered
// (descending), then by start time. The rationale is written before any 2018
// data is scanned: hijacks are new relationships that many peers accept. The
// same report also gives the hijack's rank under two alternatives (by
// duration, by address count) so the result can't hide behind one choice."
//
// Rationale, written before any 2018 data was scanned: hijacks are new
// relationships that many peers accept. A conflict that was already running
// when the window opened is an old, settled relationship (a customer
// more-specific, a scrubbing service), so only conflicts that begin inside the
// window count. Among those, one that many of the collector's peers accepted
// propagated widely, which is what makes a hijack harmful; addresses covered
// break ties by impact; earlier start breaks the rest.
//
// Every ordering ends with Start ascending, then Child id ascending, then
// Ancestor id ascending, so ranks are fully deterministic.
package detect

import (
	"cmp"
	"slices"
)

// Conflict says that during [Start, End) (Unix seconds) prefix Child was
// announced with origin set ChildSet while its nearest announced covering
// prefix, Ancestor, had origin set AncSet, and ChildSet is not a subset of
// AncSet.
type Conflict struct {
	Child, Ancestor int32  // prefix ids in the index
	ChildSet        uint32 // origin set ids in the index
	AncSet          uint32
	Start, End      int64
	// PeersSeen is how many peers announced the child's set when it began.
	PeersSeen uint8
	// Addresses is the child's size: 2^(32-len) for IPv4; for IPv6
	// 2^min(64, 128-len), capped at the largest uint64.
	Addresses uint64
}

// Ranked is a conflict and its rank, 1 for the first.
type Ranked struct {
	Rank int
	C    Conflict
}

// RankDDR13 is the pre-registered ranking: conflicts that began inside the
// window (Start > windowStart), ordered by PeersSeen descending, Addresses
// descending, Start ascending, then Child and Ancestor ids ascending.
func RankDDR13(cs []Conflict, windowStart int64) []Ranked {
	return rank(cs, windowStart, func(a, b Conflict) int {
		if c := cmp.Compare(b.PeersSeen, a.PeersSeen); c != 0 {
			return c
		}
		return cmp.Compare(b.Addresses, a.Addresses)
	})
}

// RankByDuration is the first alternative reported alongside DDR-13:
// conflicts that began inside the window by duration (End - Start)
// descending, then the same tie-breaks.
func RankByDuration(cs []Conflict, windowStart int64) []Ranked {
	return rank(cs, windowStart, func(a, b Conflict) int {
		return cmp.Compare(b.End-b.Start, a.End-a.Start)
	})
}

// RankByAddresses is the second alternative reported alongside DDR-13:
// conflicts that began inside the window by Addresses descending, then the
// same tie-breaks.
func RankByAddresses(cs []Conflict, windowStart int64) []Ranked {
	return rank(cs, windowStart, func(a, b Conflict) int {
		return cmp.Compare(b.Addresses, a.Addresses)
	})
}

// rank keeps the conflicts with Start > windowStart and sorts them by key,
// then Start, Child and Ancestor ascending. cs is not modified.
func rank(cs []Conflict, windowStart int64, key func(a, b Conflict) int) []Ranked {
	kept := make([]Conflict, 0, len(cs))
	for _, c := range cs {
		if c.Start > windowStart {
			kept = append(kept, c)
		}
	}
	slices.SortFunc(kept, func(a, b Conflict) int {
		if c := key(a, b); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Start, b.Start); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Child, b.Child); c != 0 {
			return c
		}
		return cmp.Compare(a.Ancestor, b.Ancestor)
	})
	out := make([]Ranked, len(kept))
	for i, c := range kept {
		out[i] = Ranked{Rank: i + 1, C: c}
	}
	return out
}
