package reduce

import (
	"net/netip"
	"slices"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
)

// PeerDrift counts one peer's prefixes by how the replayed state and a table
// dump compare. A prefix counts only if at least one of the two has an origin.
type PeerDrift struct {
	Peer      mrt.PeerKey
	Equal     int // same origin in both
	OnlyState int // announced in the state, absent from the dump
	OnlyDump  int // announced in the dump, absent from the state
	Differ    int // announced in both, different origins
}

// Drift is the result of comparing the state with a table dump, over
// (peer, prefix) pairs of the listed peers. PerPeer is in peer-slot order.
type Drift struct {
	T                                  uint32
	Equal, OnlyState, OnlyDump, Differ int
	PerPeer                            []PeerDrift
}

// Agreement is the fraction of compared pairs that are equal; 1 when there is
// nothing to compare.
func (d Drift) Agreement() float64 { return agreement(d.Equal, d.OnlyState, d.OnlyDump, d.Differ) }

// Agreement is like Drift.Agreement, for one peer.
func (d PeerDrift) Agreement() float64 {
	return agreement(d.Equal, d.OnlyState, d.OnlyDump, d.Differ)
}

func agreement(equal, onlyState, onlyDump, differ int) float64 {
	total := equal + onlyState + onlyDump + differ
	if total == 0 {
		return 1
	}
	return float64(equal) / float64(total)
}

// InitFromRIB sets every listed peer's origins from a table dump and holds the
// baseline Change of each announced prefix at T = dumpTime; they are emitted
// in prefix-id order (first-seen order in the dump) with the rest of that
// second. It is meant for a Reducer that has seen no records yet.
//
// Every entry is taken at dumpTime, whatever its own T (a dump takes several
// seconds to write). Entries of unlisted peers are ignored; if a peer lists a
// prefix more than once (add-path), the last entry wins.
func (r *Reducer) InitFromRIB(dumpTime uint32, entries []mrt.RIBEntry) {
	r.advance(dumpTime)
	r.applyDump(entries, nil)
}

// Resync compares the state with a table dump, then sets the state to the dump
// and holds a Change at dumpTime for each prefix whose union of origins
// changed. Records stamped before dumpTime must be applied first; records
// stamped at dumpTime or later, afterwards. Entries are read as by InitFromRIB.
func (r *Reducer) Resync(dumpTime uint32, entries []mrt.RIBEntry) Drift {
	r.advance(dumpTime)
	d := Drift{T: dumpTime, PerPeer: make([]PeerDrift, len(r.origins))}
	for p, slot := range r.peerSlot {
		d.PerPeer[slot].Peer = p
	}
	r.applyDump(entries, d.PerPeer)
	for _, p := range d.PerPeer {
		d.Equal += p.Equal
		d.OnlyState += p.OnlyState
		d.OnlyDump += p.OnlyDump
		d.Differ += p.Differ
	}
	return d
}

// applyDump replaces the per-peer state with the dump, counting into drift
// (by slot) unless it is nil, and recomputes every prefix that differs.
func (r *Reducer) applyDump(entries []mrt.RIBEntry, drift []PeerDrift) {
	next := make([][]uint32, len(r.origins))
	for slot := range next {
		next[slot] = make([]uint32, len(r.prefixes))
	}
	// A dump lists all peers of a prefix together: remember the last lookup.
	var lastPrefix netip.Prefix
	var lastID uint32
	for i := range entries {
		e := &entries[i]
		slot, ok := r.peerSlot[e.Peer]
		if !ok || !e.Prefix.IsValid() || e.Origin == 0 {
			continue
		}
		if e.Prefix != lastPrefix {
			id, seen := r.prefixID[e.Prefix]
			if !seen {
				id = r.addPrefix(e.Prefix)
			}
			lastPrefix, lastID = e.Prefix, id
		}
		o := next[slot]
		if int(lastID) >= len(o) {
			o = slices.Grow(o, int(lastID)+1-len(o))[:int(lastID)+1]
			next[slot] = o
		}
		o[lastID] = e.Origin
	}

	prev := r.origins
	r.origins = next
	for id := range uint32(len(r.prefixes)) { //nolint:gosec // prefix count well below 2^32
		changed := false
		for slot := range next {
			was, is := originAt(prev[slot], id), originAt(next[slot], id)
			if was != is {
				changed = true
			}
			if drift == nil {
				continue
			}
			switch d := &drift[slot]; {
			case was == is:
				if is != 0 {
					d.Equal++
				}
			case is == 0:
				d.OnlyState++
			case was == 0:
				d.OnlyDump++
			default:
				d.Differ++
			}
		}
		if changed {
			r.recompute(id)
		}
	}
}

func originAt(origins []uint32, id uint32) uint32 {
	if int(id) >= len(origins) {
		return 0
	}
	return origins[id]
}
