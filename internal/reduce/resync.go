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

// Disagreement is one (peer, prefix) pair that the state and a table dump
// hold differently. State and Dump are the origins; 0 means not announced.
type Disagreement struct {
	Peer        mrt.PeerKey
	Prefix      netip.Prefix
	State, Dump uint32
	// AddPath is set when the dump holds more than one path for this peer
	// and prefix; Dump is then the last one's origin.
	AddPath bool
}

// Dump streams the entries of one table dump: it calls yield once per entry,
// in dump order, stops at the first error yield returns and returns that or
// its own error. A nil return means the dump was read completely. The entries
// are never collected, so the stream may be arbitrarily long.
type Dump func(yield func(mrt.RIBEntry) error) error

// InitFromRIB sets every listed peer's origins from a table dump and holds the
// baseline Change of each announced prefix at T = dumpTime; they are emitted
// in prefix-id order (first-seen order in the dump) with the rest of that
// second. It is meant for a Reducer that has seen no records yet.
//
// Every entry is taken at dumpTime, whatever its own T (a dump takes several
// seconds to write). Entries of unlisted peers are ignored; if a peer lists a
// prefix more than once (add-path), the last entry wins.
//
// When the dump returns an error nothing is applied: the Reducer is left as it
// was, and that error is returned.
func (r *Reducer) InitFromRIB(dumpTime uint32, dump Dump) error {
	return r.applyDump(dumpTime, dump, nil, nil)
}

// Resync compares the state with a table dump, then sets the state to the dump
// and holds a Change at dumpTime for each prefix whose union of origins
// changed. Records stamped before dumpTime must be applied first; records
// stamped at dumpTime or later, afterwards. Entries are read, and a dump that
// fails is dropped, as by InitFromRIB.
func (r *Reducer) Resync(dumpTime uint32, dump Dump) (Drift, error) {
	return r.ResyncEach(dumpTime, dump, nil)
}

// ResyncEach is Resync that also calls each, unless it is nil, once for every
// (peer, prefix) pair that differs, in prefix-id and then peer-slot order.
// each must not call the Reducer.
func (r *Reducer) ResyncEach(dumpTime uint32, dump Dump, each func(Disagreement)) (Drift, error) {
	d := Drift{T: dumpTime, PerPeer: make([]PeerDrift, len(r.origins))}
	for p, slot := range r.peerSlot {
		d.PerPeer[slot].Peer = p
	}
	if err := r.applyDump(dumpTime, dump, d.PerPeer, each); err != nil {
		return Drift{}, err
	}
	for _, p := range d.PerPeer {
		d.Equal += p.Equal
		d.OnlyState += p.OnlyState
		d.OnlyDump += p.OnlyDump
		d.Differ += p.Differ
	}
	return d, nil
}

// applyDump replaces the per-peer state with the dump, counting into drift
// (by slot) unless it is nil and reporting differing pairs to each, and
// recomputes every prefix that differs. Until the dump is complete only next
// and new prefix ids are written, so a failed dump is undone by dropping them.
func (r *Reducer) applyDump(dumpTime uint32, dump Dump, drift []PeerDrift, each func(Disagreement)) error {
	known := len(r.prefixes)
	next := make([][]uint32, len(r.origins))
	for slot := range next {
		next[slot] = make([]uint32, known)
	}
	// A dump lists all peers of a prefix together: remember the last lookup.
	var lastPrefix netip.Prefix
	var lastID uint32
	// The pairs the dump lists more than once, for Disagreement.AddPath.
	var multi map[uint64]bool
	if each != nil {
		multi = make(map[uint64]bool)
	}
	pair := func(id uint32, slot int) uint64 { return uint64(id)*MaxPeers + uint64(slot) } //nolint:gosec // slot < MaxPeers
	err := dump(func(e mrt.RIBEntry) error {
		slot, ok := r.peerSlot[e.Peer]
		if !ok || !e.Prefix.IsValid() || e.Origin == 0 {
			return nil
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
		if multi != nil && o[lastID] != 0 {
			multi[pair(lastID, slot)] = true
		}
		o[lastID] = e.Origin
		return nil
	})
	if err != nil {
		r.dropPrefixes(known)
		return err // the dump's own error
	}

	r.advance(dumpTime)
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
			if each != nil && was != is {
				each(Disagreement{Peer: drift[slot].Peer, Prefix: r.prefixes[id], State: was, Dump: is, AddPath: multi[pair(id, slot)]})
			}
		}
		if changed {
			r.recompute(id)
		}
	}
	return nil
}

// dropPrefixes removes the prefix ids from n up, none of which may have had an
// origin yet.
func (r *Reducer) dropPrefixes(n int) {
	for _, p := range r.prefixes[n:] {
		delete(r.prefixID, p)
	}
	r.prefixes = r.prefixes[:n]
	r.curSet = r.curSet[:n]
	r.curPeers = r.curPeers[:n]
	r.emitSet = r.emitSet[:n]
	r.emitPeers = r.emitPeers[:n]
	r.isHeld = r.isHeld[:n]
}

func originAt(origins []uint32, id uint32) uint32 {
	if int(id) >= len(origins) {
		return 0
	}
	return origins[id]
}
