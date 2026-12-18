package detect

import (
	"net/netip"
	"slices"
)

// History holds the origins the selected peers announced for each prefix
// during a fixed lookback before a window (v2 Novel's history; DDR-14 fixes
// the lookback at 3 days for every incident and ordinary day). Add every
// (prefix, origin) seen, then call Seal once; SeenUnder may be called only
// after Seal. Not safe for concurrent use.
type History struct {
	pairs  map[histKey]struct{}
	by     map[uint32][]netip.Prefix // origin -> its prefixes, by address then length (after Seal)
	sealed bool
}

type histKey struct {
	origin uint32
	p      netip.Prefix
}

// NewHistory returns an empty History.
func NewHistory() *History { return &History{pairs: make(map[histKey]struct{})} }

// Add records that origin announced p. Origin 0 (a withdrawal) is ignored.
func (h *History) Add(p netip.Prefix, origin uint32) {
	if h.sealed {
		panic("detect: History.Add after Seal")
	}
	if origin != 0 {
		h.pairs[histKey{origin, p.Masked()}] = struct{}{}
	}
}

// Merge adds every pair of o to h.
func (h *History) Merge(o *History) {
	for k := range o.pairs {
		h.Add(k.p, k.origin)
	}
}

// Len is the number of distinct (prefix, origin) pairs.
func (h *History) Len() int { return len(h.pairs) }

// Seal indexes the pairs by origin; no Add after it.
func (h *History) Seal() {
	h.by = make(map[uint32][]netip.Prefix)
	for k := range h.pairs {
		h.by[k.origin] = append(h.by[k.origin], k.p)
	}
	for _, ps := range h.by {
		slices.SortFunc(ps, comparePrefix)
	}
	h.sealed = true
}

// SeenUnder reports whether origin was seen for anc or any prefix inside it.
func (h *History) SeenUnder(anc netip.Prefix, origin uint32) bool {
	if !h.sealed {
		panic("detect: History.SeenUnder before Seal")
	}
	ps := h.by[origin]
	anc = anc.Masked()
	i, _ := slices.BinarySearchFunc(ps, anc.Addr(), func(p netip.Prefix, a netip.Addr) int { return p.Addr().Compare(a) })
	for ; i < len(ps) && anc.Contains(ps[i].Addr()); i++ {
		if ps[i].Bits() >= anc.Bits() {
			return true
		}
	}
	return false
}

func comparePrefix(a, b netip.Prefix) int {
	if c := a.Addr().Compare(b.Addr()); c != 0 {
		return c
	}
	return a.Bits() - b.Bits()
}
