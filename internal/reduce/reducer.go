package reduce

import (
	"errors"
	"fmt"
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

// Reducer tracks per-peer origin ASNs per prefix and emits Changes whenever
// the union of distinct origins across tracked peers changes.
type Reducer struct {
	peerSlot map[mrt.PeerKey]int
	in       *Interner
	emit     func(Change)

	prefixID map[netip.Prefix]uint32
	prefixes []netip.Prefix
	origins  [][]uint32 // [slot][prefixID]; 0 = not announced, ASSetOrigin kept as a value
	curSet   []uint32   // [prefixID] current union set id
	curPeers []uint8    // [prefixID] peers_seen snapshot at last origin-set change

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
	return &Reducer{
		peerSlot: peerSlot,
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
	var newOrigin uint32
	if !u.Withdraw {
		newOrigin = u.Origin
	}
	id, seen := r.prefixID[u.Prefix]
	if !seen {
		if newOrigin == 0 {
			return
		}
		id = uint32(len(r.prefixes)) //nolint:gosec // prefix count well below 2^32
		r.prefixID[u.Prefix] = id
		r.prefixes = append(r.prefixes, u.Prefix)
		r.curSet = append(r.curSet, 0)
		r.curPeers = append(r.curPeers, 0)
	}
	r.setOrigin(slot, id, u.T, newOrigin)
}

// ApplyState handles a BGP FSM state transition. When a tracked peer leaves
// Established (Old == 6 && New != 6), every prefix it currently announces is
// withdrawn at s.T in ascending prefix-id order.
func (r *Reducer) ApplyState(s mrt.StateChange) {
	slot, ok := r.peerSlot[s.Peer]
	if !ok {
		return
	}
	if s.Old != mrt.StateEstablished || s.New == mrt.StateEstablished {
		return
	}
	orig := r.origins[slot]
	for id := uint32(0); int(id) < len(orig); id++ {
		if orig[id] != 0 {
			r.setOrigin(slot, id, s.T, 0)
		}
	}
}

func (r *Reducer) setOrigin(slot int, id, t, newOrigin uint32) {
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
	// peers_seen is a snapshot at the last origin-set change.
	r.curPeers[id] = peersSeen
	if r.emit != nil {
		r.emit(Change{
			T:         t,
			Prefix:    r.prefixes[id],
			Set:       setID,
			PeersSeen: peersSeen,
		})
	}
}

// Prefixes returns all known prefixes in prefix-id order.
func (r *Reducer) Prefixes() []netip.Prefix {
	return slices.Clone(r.prefixes)
}

// Current returns the current union set ID and peers_seen snapshot for p.
func (r *Reducer) Current(p netip.Prefix) (set uint32, peersSeen uint8, ok bool) {
	id, ok := r.prefixID[p]
	if !ok {
		return 0, 0, false
	}
	return r.curSet[id], r.curPeers[id], true
}
