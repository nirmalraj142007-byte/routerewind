package index

import (
	"errors"
	"fmt"
	"math"
)

// ErrInvalid is the error Validate wraps: the index breaks an invariant.
var ErrInvalid = errors.New("index: invalid")

// Names of the invariants, as Validate's errors give them (after ErrInvalid).
const (
	InvWindow     = "window"      // Base < End, End-Base fits 32 bits
	InvLengths    = "lengths"     // the arrays' lengths agree with each other
	InvOff        = "off"         // Off starts at 0, is monotone and Off[P] == len(Ev)
	InvTimeOrder  = "time order"  // within a prefix T is strictly increasing
	InvEventEnd   = "event end"   // every T < End-Base
	InvAdjacent   = "adjacent"    // adjacent Sets of a prefix differ; the first is not 0
	InvSetRange   = "set range"   // every Set < number of sets
	InvSetOff     = "set off"     // SetOff starts at 0, is monotone, ends at len(ASNs)
	InvSetZero    = "set 0"       // set 0 is empty, and only set 0
	InvSetASNs    = "set asns"    // each set's ASNs are sorted and unique
	InvLens       = "lens"        // each Lens byte is a length its family has
	InvCanonical  = "canonical"   // each prefix is masked to its length
	InvPrefixSort = "prefix sort" // prefixes are sorted and unique
	InvParent     = "parent"      // Parent[i] is -1 or the nearest strict cover, earlier
	InvGaps       = "gaps"        // gaps are non-empty, sorted, disjoint, inside the window
	InvPeersSeen  = "peers_seen"  // len(PeersSeen) == len(Ev)
)

func invalid(inv, format string, args ...any) error {
	return fmt.Errorf("%w: %s: %s", ErrInvalid, inv, fmt.Sprintf(format, args...))
}

// Validate checks every invariant of the index (blueprint §6) and returns
// ErrInvalid, wrapped, naming the first one broken. LPM and Gen are not
// checked: LPM is derived from Prefixes and Lens by whoever builds the index.
//
// The lengths are checked first, so the later checks never index out of
// bounds: Validate does not panic on any index, however damaged. O(P + E +
// sets + ASNs + gaps) time; no allocation.
func (ix *Index) Validate() error {
	if ix.End <= ix.Base || ix.End-ix.Base > math.MaxUint32 {
		return invalid(InvWindow, "[%d, %d)", ix.Base, ix.End)
	}
	p := len(ix.Prefixes)
	switch {
	case len(ix.Lens) != p || len(ix.Parent) != p || len(ix.Off) != p+1:
		return invalid(InvLengths, "%d prefixes, %d lens, %d parents, %d off", p, len(ix.Lens), len(ix.Parent), len(ix.Off))
	case len(ix.SetOff) == 0:
		return invalid(InvLengths, "no set offsets")
	case uint64(len(ix.Ev)) > math.MaxUint32: //nolint:gosec // a length
		return invalid(InvLengths, "%d events do not fit 32-bit offsets", len(ix.Ev))
	}
	if len(ix.PeersSeen) != len(ix.Ev) {
		return invalid(InvPeersSeen, "%d entries for %d events", len(ix.PeersSeen), len(ix.Ev))
	}
	if err := ix.validateSets(); err != nil {
		return err
	}
	if err := ix.validateEvents(); err != nil {
		return err
	}
	if err := ix.validatePrefixes(); err != nil {
		return err
	}
	if err := ix.validateParent(); err != nil {
		return err
	}
	return ix.validateGaps()
}

func (ix *Index) validateSets() error {
	so := ix.SetOff
	if so[0] != 0 {
		return invalid(InvSetOff, "starts at %d", so[0])
	}
	for s := 1; s < len(so); s++ {
		if so[s] < so[s-1] {
			return invalid(InvSetOff, "decreases at %d", s)
		}
	}
	if last := so[len(so)-1]; uint64(last) != uint64(len(ix.ASNs)) { //nolint:gosec // a length
		return invalid(InvSetOff, "ends at %d, there are %d ASNs", last, len(ix.ASNs))
	}
	nsets := len(so) - 1
	if nsets == 0 || so[1] != 0 {
		return invalid(InvSetZero, "set 0 is missing or not empty")
	}
	for s := 1; s < nsets; s++ {
		lo, hi := so[s], so[s+1]
		if lo == hi {
			return invalid(InvSetZero, "set %d is empty", s)
		}
		for i := lo + 1; i < hi; i++ {
			if ix.ASNs[i] <= ix.ASNs[i-1] {
				return invalid(InvSetASNs, "set %d is not sorted and unique", s)
			}
		}
	}
	return nil
}

func (ix *Index) validateEvents() error {
	off := ix.Off
	if off[0] != 0 {
		return invalid(InvOff, "starts at %d", off[0])
	}
	for i := 1; i < len(off); i++ {
		if off[i] < off[i-1] {
			return invalid(InvOff, "decreases at %d", i)
		}
	}
	if last := off[len(off)-1]; uint64(last) != uint64(len(ix.Ev)) { //nolint:gosec // a length
		return invalid(InvOff, "ends at %d, there are %d events", last, len(ix.Ev))
	}
	nsets := uint64(len(ix.SetOff) - 1) //nolint:gosec // a length, at least 1
	span := uint64(ix.End - ix.Base)    //nolint:gosec // positive, checked by Validate
	for id := 0; id+1 < len(off); id++ {
		prev := uint32(0) // withdrawn before the first event
		for k := off[id]; k < off[id+1]; k++ {
			e := ix.Ev[k]
			switch {
			case uint64(e.Set) >= nsets:
				return invalid(InvSetRange, "event %d of prefix %d has set %d of %d", k, id, e.Set, nsets)
			case uint64(e.T) >= span:
				return invalid(InvEventEnd, "event %d of prefix %d at %d, the window has %d seconds", k, id, e.T, span)
			case k > off[id] && e.T <= ix.Ev[k-1].T:
				return invalid(InvTimeOrder, "event %d of prefix %d at %d, after %d", k, id, e.T, ix.Ev[k-1].T)
			case e.Set == prev:
				return invalid(InvAdjacent, "event %d of prefix %d repeats set %d", k, id, e.Set)
			}
			prev = e.Set
		}
	}
	return nil
}

func (ix *Index) validatePrefixes() error {
	for id := range ix.Prefixes {
		b := ix.Lens[id]
		if b > 32 && b < lenV6Host {
			return invalid(InvLens, "prefix %d has length byte %#x", id, b)
		}
		v6, bits := decodeLen(b)
		a := &ix.Prefixes[id]
		width := 16
		if !v6 {
			width = 4
		}
		// Every bit after the length is zero: for IPv4 this includes the 12
		// bytes after the address.
		for i := range 16 {
			var keep byte
			switch {
			case i >= width:
			case 8*(i+1) <= bits:
				keep = 0xff
			case 8*i < bits:
				keep = byte(0xff) << (8 - bits%8)
			}
			if a[i]&^keep != 0 {
				return invalid(InvCanonical, "prefix %d (%v) has bits after its length", id, ix.Prefix(uint32(id))) //nolint:gosec // id < P
			}
		}
		if id > 0 && comparePrefix(ix.Prefix(uint32(id-1)), ix.Prefix(uint32(id))) >= 0 { //nolint:gosec // id < P
			return invalid(InvPrefixSort, "prefix %d (%v) does not sort after %d (%v)", id, ix.Prefix(uint32(id)), id-1, ix.Prefix(uint32(id-1))) //nolint:gosec // id < P
		}
	}
	return nil
}

// validateParent checks Parent against the forest's stack sweep (BuildForest)
// without allocating: on sorted unique prefixes, the top of the stack is the
// nearest strict cover, so any other value is wrong.
func (ix *Index) validateParent() error {
	var buf [maxChain]int32
	stack := buf[:0]
	for id, p := range ix.Parent {
		for len(stack) > 0 && !covers(ix, int(stack[len(stack)-1]), id) {
			stack = stack[:len(stack)-1]
		}
		want := int32(-1)
		if len(stack) > 0 {
			want = stack[len(stack)-1]
		}
		switch {
		case p == want:
		case p == -1:
			return invalid(InvParent, "prefix %d has none, its nearest cover is %d", id, want)
		case p < -1 || int(p) >= id:
			return invalid(InvParent, "prefix %d has parent %d, not -1 or an earlier id", id, p)
		case !covers(ix, int(p), id):
			return invalid(InvParent, "prefix %d has parent %d, which does not strictly cover it", id, p)
		default:
			return invalid(InvParent, "prefix %d has parent %d, its nearest cover is %d", id, p, want)
		}
		if len(stack) < maxChain {
			stack = append(stack, int32(id)) //nolint:gosec // at most MaxPrefixes
		}
	}
	return nil
}

func (ix *Index) validateGaps() error {
	span := uint64(ix.End - ix.Base) //nolint:gosec // positive, checked by Validate
	for i, g := range ix.Gaps {
		switch {
		case g.Start >= g.End:
			return invalid(InvGaps, "gap %d [%d, %d) is empty", i, g.Start, g.End)
		case uint64(g.End) > span:
			return invalid(InvGaps, "gap %d [%d, %d) ends after the window's %d seconds", i, g.Start, g.End, span)
		case i > 0 && g.Start < ix.Gaps[i-1].End:
			return invalid(InvGaps, "gap %d [%d, %d) overlaps or precedes [%d, %d)", i, g.Start, g.End, ix.Gaps[i-1].Start, ix.Gaps[i-1].End)
		}
	}
	return nil
}
