package reduce

import (
	"errors"
	"fmt"
	"math"
	"net/netip"
	"slices"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
)

// State is everything a Reducer and its Interner carry from one run to the
// next (DDR-9): with it, a later run continues the Change stream exactly where
// this one stopped, without a table dump.
type State struct {
	Peers    []mrt.PeerKey  // by slot
	PeerUp   []bool         // [slot] session Established
	Prefixes []netip.Prefix // in reducer id order (first seen)
	Origin   [][]uint32     // [slot][prefix id]: the peer's origin, 0 when it does not announce the prefix
	CurSet   []uint32       // [prefix id] union set id
	CurPeers []uint8        // [prefix id] peers_seen as of the last set change
	Sets     [][]uint32     // the Interner's sets in id order; Sets[0] is the empty set

	// The input cursor. CursorTime is the Reducer's current second: records
	// after the snapshot must be stamped later. CursorFile is the caller's
	// (the last input file applied); Snapshot leaves it empty.
	CursorFile string
	CursorTime int64

	// Pending are Changes already emitted but stamped at or after the end of
	// the window the caller published (records of a file that run past its
	// end): the next run indexes them first, in this order. Snapshot leaves
	// it empty and Restore ignores it; ingest fills and reads it.
	Pending []Change
}

// Snapshot seals the current second (see Seal), then returns a copy of the
// state: records that follow, stamped at or before CursorTime, belong to the
// second after it, in this Reducer and in one restored from the copy alike.
// The copy shares nothing with the Reducer.
func (r *Reducer) Snapshot() *State {
	r.Seal()
	n := len(r.prefixes)
	st := &State{
		Peers:      make([]mrt.PeerKey, len(r.origins)),
		PeerUp:     slices.Clone(r.peerUp),
		Prefixes:   slices.Clone(r.prefixes),
		Origin:     make([][]uint32, len(r.origins)),
		CurSet:     slices.Clone(r.curSet),
		CurPeers:   slices.Clone(r.curPeers),
		Sets:       make([][]uint32, len(r.in.sets)),
		CursorTime: int64(r.now),
	}
	for p, slot := range r.peerSlot {
		st.Peers[slot] = p
	}
	flat := make([]uint32, len(r.origins)*n)
	for slot, o := range r.origins {
		row := flat[slot*n : (slot+1)*n : (slot+1)*n]
		copy(row, o)
		st.Origin[slot] = row
	}
	for id, set := range r.in.sets {
		st.Sets[id] = slices.Clone(set)
	}
	return st
}

// ErrState is returned (wrapped) by Restore for a State that is not one a
// Reducer could have had.
var ErrState = errors.New("reduce: inconsistent state")

func errState(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrState, fmt.Sprintf(format, args...))
}

// Restore makes the Reducer and Interner that st was taken from, emitting
// through emit. Fed the records that followed the snapshot, the Reducer emits
// the Changes the original would have emitted, and its Interner hands out the
// same ids. st is checked first: shapes, canonical unique prefixes, sorted
// unique distinct sets, and that every CurSet is the union of the peers'
// origins. st is not kept: the Reducer has its own copies.
func Restore(st *State, emit func(Change)) (*Reducer, *Interner, error) {
	if err := checkState(st); err != nil {
		return nil, nil, err
	}
	in := NewInterner()
	for id, set := range st.Sets[1:] {
		if got := in.Intern(set); got != uint32(id+1) { //nolint:gosec // checked against MaxUint32
			return nil, nil, errState("set %d repeats set %d", id+1, got)
		}
	}
	r, err := New(st.Peers, in, emit)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrState, err)
	}
	n := len(st.Prefixes)
	r.peerUp = slices.Clone(st.PeerUp)
	r.prefixes = slices.Clone(st.Prefixes)
	r.prefixID = make(map[netip.Prefix]uint32, n)
	for id, p := range r.prefixes {
		if _, dup := r.prefixID[p]; dup {
			return nil, nil, errState("prefix %v twice", p)
		}
		r.prefixID[p] = uint32(id) //nolint:gosec // checked against MaxUint32
	}
	flat := make([]uint32, len(st.Peers)*n)
	for slot, o := range st.Origin {
		r.origins[slot] = flat[slot*n : (slot+1)*n : (slot+1)*n]
		copy(r.origins[slot], o)
	}
	r.curSet = slices.Clone(st.CurSet)
	r.curPeers = slices.Clone(st.CurPeers)
	// Snapshot flushed: what was emitted last is the current state.
	r.emitSet = slices.Clone(st.CurSet)
	r.emitPeers = slices.Clone(st.CurPeers)
	r.isHeld = make([]bool, n)
	r.now = uint32(st.CursorTime) //nolint:gosec // checked by checkState
	r.sealed = true               // Snapshot sealed it

	// Every CurSet is the union of the peers' origins.
	for id := range uint32(n) { //nolint:gosec // checked against MaxUint32
		buf := r.scratch[:0]
		for _, o := range r.origins {
			if o[id] != 0 {
				buf = append(buf, o[id])
			}
		}
		slices.Sort(buf)
		buf = slices.Compact(buf)
		if !slices.Equal(buf, st.Sets[st.CurSet[id]]) {
			return nil, nil, errState("prefix %v: set %d is not the union of its origins %v", r.prefixes[id], st.CurSet[id], buf)
		}
		if (st.CurSet[id] == 0) != (st.CurPeers[id] == 0) || int(st.CurPeers[id]) > len(st.Peers) {
			return nil, nil, errState("prefix %v: set %d seen by %d peers", r.prefixes[id], st.CurSet[id], st.CurPeers[id])
		}
	}
	return r, in, nil
}

// checkState checks the shapes and the parts of st that Intern and New would
// otherwise panic or fail on.
func checkState(st *State) error {
	np, n := len(st.Peers), len(st.Prefixes)
	switch {
	case np > MaxPeers:
		return errState("%d peers, at most %d", np, MaxPeers)
	case len(st.PeerUp) != np || len(st.Origin) != np:
		return errState("%d peers, %d peer_up, %d origin rows", np, len(st.PeerUp), len(st.Origin))
	case uint64(n) >= math.MaxUint32 || uint64(len(st.Sets)) >= math.MaxUint32: //nolint:gosec // lengths
		return errState("%d prefixes, %d sets", n, len(st.Sets))
	case len(st.CurSet) != n || len(st.CurPeers) != n:
		return errState("%d prefixes, %d cur_set, %d cur_peers", n, len(st.CurSet), len(st.CurPeers))
	case len(st.Sets) == 0 || len(st.Sets[0]) != 0:
		return errState("set 0 must be the empty set")
	case st.CursorTime < 0 || st.CursorTime > math.MaxUint32:
		return errState("cursor time %d", st.CursorTime)
	}
	for slot, o := range st.Origin {
		if len(o) != n {
			return errState("origin row %d has %d entries for %d prefixes", slot, len(o), n)
		}
	}
	for id, p := range st.Prefixes {
		if !p.IsValid() || p != p.Masked() || p.Addr().Zone() != "" {
			return errState("prefix %d (%v) is not canonical", id, p)
		}
	}
	for id, set := range st.Sets[1:] {
		if len(set) == 0 {
			return errState("set %d is empty", id+1)
		}
		for i := 1; i < len(set); i++ {
			if set[i] <= set[i-1] {
				return errState("set %d is not sorted and unique", id+1)
			}
		}
	}
	for id, s := range st.CurSet {
		if int(s) >= len(st.Sets) {
			return errState("prefix %d has set %d of %d", id, s, len(st.Sets))
		}
	}
	return nil
}
