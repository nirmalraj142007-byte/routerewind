package index

import (
	"fmt"
	"math"
	"net/netip"
	"slices"

	"github.com/gaissmai/bart"

	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// Merge returns the index of the window [cutoff, newEnd) made of old's events
// and the new changes (R8). Per prefix, the events before cutoff are dropped
// except the last, which is re-stamped at cutoff as the prefix's baseline
// state (a withdrawn baseline is no event at all); an event exactly at cutoff
// replaces the baseline. The new changes follow the old events; a change no
// later than the prefix's previous event (old or new) is an error. An event
// that leaves the set as it was is dropped, as Build drops it.
//
// The prefixes are the union of old's and the changes', in (family, address,
// length) order; a prefix keeps its id order but not its id. Set ids are
// stable across generations (the interner travels in the reducer state), so
// sets is the whole table: old's sets must be its first entries.
//
// For changes A and then B, cutoff >= base, Merge(Build(base, ..., A), B,
// cutoff, end) is Build(base, end, A+B) re-based at cutoff the same way
// (TestProp_MergeEqualsBuild). O(P + E_old + E_new), apart from sorting the
// prefixes that old does not have.
//
// Each event keeps its PeersSeen; a baseline event has the PeersSeen of the
// event it stands for. The gaps are old's and the new ones (Unix seconds, as
// Build takes them), cut to the new window and joined where they overlap or
// touch.
func Merge(old *Index, changes []reduce.Change, sets [][]uint32, gaps []Interval, cutoff, newEnd int64) (*Index, error) {
	switch {
	case cutoff < old.Base:
		return nil, fmt.Errorf("index: merge: cutoff %d before the old window's base %d", cutoff, old.Base)
	case newEnd < old.End:
		return nil, fmt.Errorf("index: merge: new end %d before the old window's end %d", newEnd, old.End)
	case newEnd <= cutoff || newEnd-cutoff > math.MaxUint32:
		return nil, fmt.Errorf("index: merge: bad window [%d, %d)", cutoff, newEnd)
	case len(old.PeersSeen) != len(old.Ev):
		return nil, fmt.Errorf("index: merge: the old index has %d peers_seen for %d events", len(old.PeersSeen), len(old.Ev))
	case uint64(len(old.Ev))+uint64(len(changes)) >= dropped:
		return nil, fmt.Errorf("index: merge: %d + %d events do not fit 32-bit offsets", len(old.Ev), len(changes))
	}
	ix := &Index{Gen: old.Gen + 1, Base: cutoff, End: newEnd}
	if err := ix.setSets(sets); err != nil {
		return nil, err
	}
	if err := sameSets(old, ix); err != nil {
		return nil, err
	}

	// Number each change's prefix: an old id, or oldP + its first-seen rank
	// among the prefixes old does not have.
	oldP := len(old.Prefixes)
	var fresh []netip.Prefix
	freshNum := make(map[netip.Prefix]uint32)
	num := make([]uint32, len(changes))
	for i := range changes {
		c := &changes[i]
		switch {
		case !c.Prefix.IsValid() || c.Prefix != c.Prefix.Masked():
			return nil, fmt.Errorf("index: merge: change %d: prefix %v is not canonical", i, c.Prefix)
		case int64(c.T) >= newEnd:
			return nil, fmt.Errorf("index: merge: change %d: time %d is at or after the window's end %d", i, c.T, newEnd)
		case int(c.Set) >= len(sets):
			return nil, fmt.Errorf("index: merge: change %d: set %d of %d", i, c.Set, len(sets))
		}
		if id, ok := old.LPM.Get(c.Prefix); ok {
			num[i] = id
			continue
		}
		n, ok := freshNum[c.Prefix]
		if !ok {
			n = uint32(oldP + len(fresh)) //nolint:gosec // below dropped, checked above
			freshNum[c.Prefix] = n
			fresh = append(fresh, c.Prefix)
		}
		num[i] = n
	}
	// Sort the fresh prefixes; freshOrder[k] is the number of the k-th.
	freshOrder := make([]uint32, len(fresh))
	for k := range freshOrder {
		freshOrder[k] = uint32(oldP + k) //nolint:gosec // as above
	}
	slices.SortFunc(freshOrder, func(a, b uint32) int {
		return comparePrefix(fresh[int(a)-oldP], fresh[int(b)-oldP])
	})

	// Merge the two sorted lists into the new ids; newID[n] is the new id of
	// number n.
	total := oldP + len(fresh)
	newID := make([]uint32, total)
	ix.Prefixes = make([][16]byte, total)
	ix.Lens = make([]uint8, total)
	ix.LPM = new(bart.Table[uint32])
	byNew := make([]uint32, total) // new id -> number
	for i, k, id := 0, 0, 0; id < total; id++ {
		var n uint32
		if k == len(freshOrder) || (i < oldP && comparePrefix(old.Prefix(uint32(i)), fresh[int(freshOrder[k])-oldP]) < 0) { //nolint:gosec // i < oldP
			n = uint32(i) //nolint:gosec // i < oldP
			ix.Prefixes[id], ix.Lens[id] = old.Prefixes[i], old.Lens[i]
			i++
		} else {
			n = freshOrder[k]
			p := fresh[int(n)-oldP]
			copy(ix.Prefixes[id][:], p.Addr().AsSlice())
			ix.Lens[id] = encodeLen(p)
			k++
		}
		newID[n] = uint32(id) //nolint:gosec // id < total, below dropped
		byNew[id] = n
		ix.LPM.Insert(ix.Prefix(uint32(id)), uint32(id)) //nolint:gosec // as above
	}

	// Group the changes by number with a stable counting sort, so each
	// prefix's changes keep their order.
	start := make([]uint32, total+1)
	for _, n := range num {
		start[n+1]++
	}
	for n := range total {
		start[n+1] += start[n]
	}
	next := slices.Clone(start[:total])
	grouped := make([]uint32, len(changes)) // change indexes by number
	for i, n := range num {
		grouped[next[n]] = uint32(i) //nolint:gosec // below dropped
		next[n]++
	}

	// Per prefix in new id order: old events, then new ones, cut at cutoff.
	ix.Off = make([]uint32, total+1)
	ix.Ev = make([]Event, 0, len(old.Ev)+len(changes))
	ix.PeersSeen = make([]uint8, 0, len(old.Ev)+len(changes))
	for id := range total {
		n := byNew[id]
		var cut cutter
		cut.init(ix, cutoff)
		lastT := int64(math.MinInt64)
		if int(n) < oldP {
			for k := old.Off[n]; k < old.Off[n+1]; k++ {
				e := old.Ev[k]
				lastT = old.Base + int64(e.T)
				cut.add(lastT, e.Set, old.PeersSeen[k])
			}
		}
		for _, i := range grouped[start[n]:start[n+1]] {
			c := &changes[i]
			if int64(c.T) <= lastT {
				return nil, fmt.Errorf("index: merge: change %d: %v changes at %d, after its event at %d", i, c.Prefix, c.T, lastT)
			}
			lastT = int64(c.T)
			cut.add(lastT, c.Set, c.PeersSeen)
		}
		cut.finish()
		ix.Off[id+1] = uint32(len(ix.Ev)) //nolint:gosec // below dropped
	}
	ix.Ev = slices.Clip(ix.Ev)
	ix.PeersSeen = slices.Clip(ix.PeersSeen)
	ix.Gaps = normalizeGaps(old, gaps, cutoff, newEnd)
	ix.BuildForest()
	return ix, nil
}

// cutter appends one prefix's events, given in time order, to ix.Ev: those
// before cutoff collapse into a baseline event at cutoff, and an event that
// repeats the set before it is dropped.
type cutter struct {
	ix        *Index
	cutoff    int64
	baseline  uint32 // set as of the events before cutoff seen so far
	basePeers uint8  // its PeersSeen
	past      bool   // an event at or after cutoff was added
	prev      uint32 // set of the last appended event, 0 before the first
}

func (c *cutter) init(ix *Index, cutoff int64) { *c = cutter{ix: ix, cutoff: cutoff} }

func (c *cutter) add(t int64, set uint32, peers uint8) {
	if t < c.cutoff {
		if set != c.baseline { // a repeat keeps the PeersSeen of the event it repeats
			c.baseline, c.basePeers = set, peers
		}
		return
	}
	if !c.past {
		c.past = true
		if t > c.cutoff || set == c.baseline { // at cutoff, a repeat of the baseline is the baseline
			c.put(c.cutoff, c.baseline, c.basePeers)
		}
	}
	c.put(t, set, peers)
}

func (c *cutter) finish() {
	if !c.past {
		c.put(c.cutoff, c.baseline, c.basePeers)
	}
}

func (c *cutter) put(t int64, set uint32, peers uint8) {
	if set == c.prev {
		return
	}
	c.prev = set
	c.ix.Ev = append(c.ix.Ev, Event{T: uint32(t - c.cutoff), Set: set}) //nolint:gosec // inside the window, checked by Merge
	c.ix.PeersSeen = append(c.ix.PeersSeen, peers)
}

// sameSets checks that old's sets are the first sets of ix.
func sameSets(old, ix *Index) error {
	ns := len(old.SetOff) - 1
	if ns > len(ix.SetOff)-1 {
		return fmt.Errorf("index: merge: the old index has %d sets, the new table %d", ns, len(ix.SetOff)-1)
	}
	if ns < 0 {
		return nil
	}
	if !slices.Equal(old.SetOff, ix.SetOff[:ns+1]) || !slices.Equal(old.ASNs, ix.ASNs[:old.SetOff[ns]]) {
		return fmt.Errorf("index: merge: the old index's sets are not the first of the new table")
	}
	return nil
}
