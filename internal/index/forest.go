package index

// The prefix forest (DDR-10): Parent[id] is the nearest strict cover of id
// among the indexed prefixes, -1 at a root. Lookup walks it from bart's longest
// match outwards instead of iterating bart's Supernets.

// maxChain is the longest chain of strictly nested prefixes of one family:
// the IPv6 lengths 0..128.
const maxChain = 129

// BuildForest sets Parent from Prefixes and Lens. Build calls it, and so does
// the segment loader when a segment has no parent section.
//
// One sweep over the ids in (family, address, length) order with a stack of
// ids. The stack always holds a chain of strictly nested prefixes, the
// innermost on top: for each id, pop while the top does not cover it; the top
// left (or none) is its nearest strict cover, because in sorted order every
// prefix that covers id comes before id, and a popped prefix covers nothing
// that comes after the id that popped it. Then push id. Each id is pushed and
// popped at most once, so the sweep is O(P); the stack never holds more than
// maxChain ids.
//
// On prefixes that are not sorted (a damaged version-1 segment) the result
// still has Parent[i] = -1 or Parent[i] < i with Parent[i] strictly covering
// i, so that Lookup's walk ends and stays in bounds.
func (ix *Index) BuildForest() {
	n := len(ix.Prefixes)
	if cap(ix.Parent) >= n {
		ix.Parent = ix.Parent[:n]
	} else {
		ix.Parent = make([]int32, n)
	}
	var buf [maxChain]int32
	stack := buf[:0]
	for id := range n {
		for len(stack) > 0 && !covers(ix, int(stack[len(stack)-1]), id) {
			stack = stack[:len(stack)-1]
		}
		if len(stack) == 0 {
			ix.Parent[id] = -1
		} else {
			ix.Parent[id] = stack[len(stack)-1]
		}
		if len(stack) < maxChain { // always: a chain of strict covers is at most maxChain long
			stack = append(stack, int32(id)) //nolint:gosec // at most MaxPrefixes
		}
	}
}

// covers reports whether prefix a strictly covers prefix b: same family, a
// shorter, and b's address cut to a's length is a's address.
func covers(ix *Index, a, b int) bool {
	v6a, la := decodeLen(ix.Lens[a])
	v6b, lb := decodeLen(ix.Lens[b])
	if v6a != v6b || la >= lb {
		return false
	}
	pa, pb := &ix.Prefixes[a], &ix.Prefixes[b]
	full := la / 8
	for i := range full {
		if pa[i] != pb[i] {
			return false
		}
	}
	if rem := la % 8; rem != 0 {
		mask := byte(0xff) << (8 - rem)
		if pa[full]&mask != pb[full]&mask {
			return false
		}
	}
	return true
}

// Depth returns the length of the longest parent chain of each family: the
// most prefixes a Lookup walks (d), the innermost and the root included. 0 for
// a family with no prefixes. O(P); Parent[i] < i is relied on, and an index
// whose Parent breaks it has depth -1.
func (ix *Index) Depth() (v4, v6 int) {
	depth := make([]int32, len(ix.Parent))
	for i, p := range ix.Parent {
		switch {
		case p < 0:
			depth[i] = 1
		case int(p) < i:
			depth[i] = depth[p] + 1
		default:
			return -1, -1
		}
		d := int(depth[i])
		if isV6, _ := decodeLen(ix.Lens[i]); isV6 {
			v6 = max(v6, d)
		} else {
			v4 = max(v4, d)
		}
	}
	return v4, v6
}

// CheckForest checks that each Parent[i] is -1 or an earlier id that strictly
// covers i. It does not check that the cover is the nearest. O(P).
func (ix *Index) CheckForest() error {
	if len(ix.Parent) != len(ix.Prefixes) || len(ix.Lens) != len(ix.Prefixes) {
		return errForest(-1, "parent has %d entries for %d prefixes", len(ix.Parent), len(ix.Prefixes))
	}
	for i, p := range ix.Parent {
		switch {
		case p == -1:
		case p < -1 || int(p) >= i:
			return errForest(i, "parent %d is not -1 or an earlier id", p)
		case !covers(ix, int(p), i):
			return errForest(i, "parent %d does not strictly cover it", p)
		}
	}
	return nil
}
