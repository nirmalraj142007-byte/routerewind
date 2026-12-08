package reduce

import (
	"errors"
	"fmt"
	"math"
	"net/netip"
	"slices"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
)

// MaxPeers is the maximum number of collector peers a Reducer supports.
const MaxPeers = 32

// Change is one union-level origin-set transition for a prefix.
type Change struct {
	T      uint32
	Prefix netip.Prefix
	Set    uint32
	// PeersSeen is a snapshot at the last origin-set change.
	PeersSeen uint8
}

// Reducer tracks per-peer origin ASNs per prefix and emits a Change whenever
// the union of distinct origins across tracked peers changes.
//
// Changes pass through a one-second buffer (R12): within a second only the
// last state of a prefix counts, and a prefix that ends the second with the
// set it started with emits nothing. The held Changes are emitted in ascending
// prefix-id order when a record of a later second arrives, or on Flush.
//
// Time never goes backwards: a record stamped before the current second is
// treated as belonging to the current second. So for each prefix the emitted
// T values are strictly increasing and adjacent Sets differ. Call Flush only
// at the end of the input; records of the flushed second must not follow it.
type Reducer struct {
	peerSlot map[mrt.PeerKey]int
	peerUp   []bool // [slot] session Established, as far as the state changes say
	in       *Interner
	emit     func(Change)

	prefixID map[netip.Prefix]uint32
	prefixes []netip.Prefix
	origins  [][]uint32 // [slot][prefixID]; 0 = not announced, ASSetOrigin kept as a value
	curSet   []uint32   // [prefixID] current union set id
	curPeers []uint8    // [prefixID] peers_seen snapshot at last origin-set change

	now       uint32   // current second
	sealed    bool     // now is sealed: a later record stamped at or before it belongs to now+1
	emitSet   []uint32 // [prefixID] set id as of the last emitted Change
	emitPeers []uint8  // [prefixID] peers_seen as of the last emitted Change
	held      []uint32 // prefix ids whose set changed in the current second
	isHeld    []bool   // [prefixID] whether the id is in held

	scratch [MaxPeers]uint32 // reusable union buffer (single-threaded reducer)
}

// New constructs a Reducer for up to MaxPeers peers (slot = index in peers).
func New(peers []mrt.PeerKey, in *Interner, emit func(Change)) (*Reducer, error) {
	if len(peers) > MaxPeers {
		return nil, fmt.Errorf("reduce: %d peers exceeds maximum %d", len(peers), MaxPeers)
	}
	if in == nil {
		return nil, errors.New("reduce: nil interner")
	}
	peerSlot := make(map[mrt.PeerKey]int, len(peers))
	for i, p := range peers {
		if _, dup := peerSlot[p]; dup {
			return nil, fmt.Errorf("reduce: duplicate peer %s AS%d", p.Addr, p.ASN)
		}
		peerSlot[p] = i
	}
	peerUp := make([]bool, len(peers))
	for i := range peerUp {
		peerUp[i] = true // listed peers are taken to be up until a state change says otherwise
	}
	return &Reducer{
		peerSlot: peerSlot,
		peerUp:   peerUp,
		in:       in,
		emit:     emit,
		prefixID: make(map[netip.Prefix]uint32),
		origins:  make([][]uint32, len(peers)),
	}, nil
}

// ApplyUpdate applies one BGP UPDATE for a prefix. Unlisted peers and no-op
// updates (where the peer's origin is unchanged) are ignored.
func (r *Reducer) ApplyUpdate(u mrt.Update) {
	slot, ok := r.peerSlot[u.Peer]
	if !ok || !u.Prefix.IsValid() {
		return
	}
	r.advance(u.T)
	var newOrigin uint32
	if !u.Withdraw {
		newOrigin = u.Origin
	}
	id, seen := r.prefixID[u.Prefix]
	if !seen {
		if newOrigin == 0 {
			return
		}
		id = r.addPrefix(u.Prefix)
	}
	r.setOrigin(slot, id, newOrigin)
}

// addPrefix assigns the next prefix id to p, which must not have one yet.
func (r *Reducer) addPrefix(p netip.Prefix) uint32 {
	id := uint32(len(r.prefixes)) //nolint:gosec // prefix count well below 2^32
	r.prefixID[p] = id
	r.prefixes = append(r.prefixes, p)
	r.curSet = append(r.curSet, 0)
	r.curPeers = append(r.curPeers, 0)
	r.emitSet = append(r.emitSet, 0)
	r.emitPeers = append(r.emitPeers, 0)
	r.isHeld = append(r.isHeld, false)
	return id
}

// ApplyState handles a BGP FSM state transition. When a tracked peer leaves
// Established (Old == 6 && New != 6), every prefix it currently announces is
// withdrawn at s.T in ascending prefix-id order.
func (r *Reducer) ApplyState(s mrt.StateChange) {
	slot, ok := r.peerSlot[s.Peer]
	if !ok {
		return
	}
	if s.New == mrt.StateEstablished {
		r.peerUp[slot] = true
		return
	}
	if s.Old != mrt.StateEstablished {
		return
	}
	r.peerUp[slot] = false
	r.advance(s.T)
	orig := r.origins[slot]
	for id := uint32(0); int(id) < len(orig); id++ {
		if orig[id] != 0 {
			r.setOrigin(slot, id, 0)
		}
	}
}

// advance moves to second t, emitting what earlier seconds still hold. A t in
// the past leaves the current second unchanged, unless it is sealed: then the
// record belongs to the next second.
func (r *Reducer) advance(t uint32) {
	if r.sealed && t <= r.now && r.now < math.MaxUint32 {
		t = r.now + 1
	}
	if t <= r.now {
		return
	}
	r.Flush()
	r.now = t
	r.sealed = false
}

// Seal flushes the current second and closes it: a record that follows,
// stamped at or before it, is taken as stamped one second later instead of
// joining it. Ingest seals at every input file boundary, and Snapshot seals,
// so a run that stops after a file and one that goes on through the next
// file emit the same Changes (incremental equals full, R10).
func (r *Reducer) Seal() {
	r.Flush()
	r.sealed = true
}

// Flush emits the Changes held for the current second, in ascending prefix-id
// order.
func (r *Reducer) Flush() {
	slices.Sort(r.held)
	for _, id := range r.held {
		r.isHeld[id] = false
		if r.curSet[id] == r.emitSet[id] {
			continue // back to the state before this second
		}
		r.emitSet[id] = r.curSet[id]
		r.emitPeers[id] = r.curPeers[id]
		if r.emit != nil {
			r.emit(Change{
				T:         r.now,
				Prefix:    r.prefixes[id],
				Set:       r.curSet[id],
				PeersSeen: r.curPeers[id],
			})
		}
	}
	r.held = r.held[:0]
}

func (r *Reducer) setOrigin(slot int, id, newOrigin uint32) {
	var old uint32
	if int(id) < len(r.origins[slot]) {
		old = r.origins[slot][id]
	}
	if old == newOrigin {
		return
	}
	if int(id) >= len(r.origins[slot]) {
		r.origins[slot] = slices.Grow(r.origins[slot], int(id)+1-len(r.origins[slot]))[:int(id)+1]
	}
	r.origins[slot][id] = newOrigin
	r.recompute(id)
}

// recompute derives the union of origins of a prefix from the per-peer state
// and, when it changed, holds the prefix for the current second.
func (r *Reducer) recompute(id uint32) {
	buf := r.scratch[:0]
	var peersSeen uint8
	for _, slotOrigins := range r.origins {
		if int(id) < len(slotOrigins) {
			if o := slotOrigins[id]; o != 0 {
				peersSeen++
				buf = append(buf, o)
			}
		}
	}

	var setID uint32
	if len(buf) > 0 {
		for i := 1; i < len(buf); i++ {
			v := buf[i]
			j := i - 1
			for j >= 0 && buf[j] > v {
				buf[j+1] = buf[j]
				j--
			}
			buf[j+1] = v
		}
		uniq := buf[:1]
		for _, v := range buf[1:] {
			if v != uniq[len(uniq)-1] {
				uniq = append(uniq, v)
			}
		}
		setID = r.in.Intern(uniq)
	}

	if setID == r.curSet[id] {
		return
	}
	r.curSet[id] = setID
	// peers_seen is a snapshot at the last origin-set change. Returning to the
	// set held before this second is not a change.
	if setID == r.emitSet[id] {
		peersSeen = r.emitPeers[id]
	}
	r.curPeers[id] = peersSeen
	if !r.isHeld[id] {
		r.isHeld[id] = true
		r.held = append(r.held, id)
	}
}

// Prefixes returns all known prefixes in prefix-id order.
func (r *Reducer) Prefixes() []netip.Prefix {
	return slices.Clone(r.prefixes)
}

// Len returns the number of known prefixes.
func (r *Reducer) Len() int { return len(r.prefixes) }

// Current returns the current union set ID and peers_seen snapshot for p,
// including changes still held for the current second.
func (r *Reducer) Current(p netip.Prefix) (set uint32, peersSeen uint8, ok bool) {
	id, ok := r.prefixID[p]
	if !ok {
		return 0, 0, false
	}
	return r.curSet[id], r.curPeers[id], true
}
