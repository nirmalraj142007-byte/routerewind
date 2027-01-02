package baseline

import (
	"net/netip"
	"slices"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// timeline is one prefix's events in time order, never empty.
type timeline struct {
	pfx netip.Prefix
	ev  []index.Event
}

// timelines groups changes into one timeline per prefix over [base, end),
// prefixes in (family, address, length) order. It keeps the events B0' keeps:
// repeats of a prefix's set, and withdrawals before its first announcement, are
// dropped. Every slice is cut, at full capacity, from one array of exactly the
// kept size, so neighbouring prefixes have neighbouring events.
func timelines(base, end int64, changes []reduce.Change) []timeline {
	type state struct{ count, lastSet uint32 }
	ids := make(map[netip.Prefix]uint32)
	var prefixes []netip.Prefix
	var states []state
	const dropped = ^uint32(0)
	of := make([]uint32, len(changes)) // the number of the prefix each change is an event of
	total := 0
	for i := range changes {
		c := &changes[i]
		of[i] = dropped
		if !c.Prefix.IsValid() || int64(c.T) < base || int64(c.T) >= end {
			continue
		}
		p := c.Prefix.Masked()
		id, ok := ids[p]
		if !ok {
			id = uint32(len(prefixes)) //nolint:gosec // prefix count fits uint32
			ids[p] = id
			prefixes = append(prefixes, p)
			states = append(states, state{})
		}
		if st := &states[id]; c.Set != st.lastSet {
			st.lastSet = c.Set
			st.count++
			of[i] = id
			total++
		}
	}

	order := make([]uint32, 0, len(prefixes))
	for id := range prefixes {
		if states[id].count > 0 {
			order = append(order, uint32(id)) //nolint:gosec // prefix count fits uint32
		}
	}
	slices.SortFunc(order, func(a, b uint32) int {
		if c := prefixes[a].Addr().Compare(prefixes[b].Addr()); c != 0 {
			return c
		}
		return prefixes[a].Bits() - prefixes[b].Bits()
	})

	all := make([]index.Event, total)
	out := make([]timeline, len(order))
	next := make([]uint32, len(prefixes)) // where the prefix's next event goes
	lo := uint32(0)
	for i, id := range order {
		hi := lo + states[id].count
		out[i] = timeline{pfx: prefixes[id], ev: all[lo:hi:hi]}
		next[id] = lo
		lo = hi
	}
	for i, id := range of {
		if id == dropped {
			continue
		}
		all[next[id]] = index.Event{T: uint32(int64(changes[i].T) - base), Set: changes[i].Set} //nolint:gosec // verified in [base, end)
		next[id]++
	}
	return out
}

// after returns the index of the first event later than rel.
func after(ev []index.Event, rel uint32) int {
	lo, hi := 0, len(ev)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1) //nolint:gosec // not negative
		if ev[mid].T <= rel {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// answer is the answer that ev[i-1] gives for pfx.
func answer(pfx netip.Prefix, ev []index.Event, i int, base, end int64) oracle.Answer {
	a := oracle.Answer{Found: true, Prefix: pfx, Set: ev[i-1].Set, Since: base + int64(ev[i-1].T), End: end}
	if i < len(ev) {
		a.End = base + int64(ev[i].T)
	}
	return a
}
