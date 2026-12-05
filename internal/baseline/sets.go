package baseline

// setTable is a structure's own copy of the origin sets, in the index's flat
// layout: set s is asns[off[s]:off[s+1]].
//
// Set-table accounting (FAIRNESS M2, one rule for every structure): each
// structure, the index included, builds its own copy of the same flattened
// set table inside its constructor, so the table is part of every measured
// size, and every Lookup resolves a set ID to its ASNs through it. The
// benchmark reports the table's own size beside the totals so it can be
// subtracted.
type setTable struct {
	off, asns []uint32
}

func newSetTable(sets [][]uint32) setTable {
	total := 0
	for _, s := range sets {
		total += len(s)
	}
	st := setTable{off: make([]uint32, 0, len(sets)+1), asns: make([]uint32, 0, total)}
	st.off = append(st.off, 0)
	for _, s := range sets {
		st.asns = append(st.asns, s...)
		st.off = append(st.off, uint32(len(st.asns))) //nolint:gosec // ASN count fits uint32
	}
	return st
}

// Origins returns the sorted ASNs of set s (nil for s = 0 or an unknown set),
// shared with the structure: it must not be modified.
func (st *setTable) Origins(s uint32) []uint32 {
	if int(s)+1 >= len(st.off) {
		return nil
	}
	lo, hi := st.off[s], st.off[s+1]
	return st.asns[lo:hi:hi]
}
