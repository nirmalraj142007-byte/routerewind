package baseline

import (
	"net/netip"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// MapSlices is baseline B0': a map from canonical prefix to a sorted,
// exact-capacity slice of index.Event, probing only the prefix lengths present
// in the dataset from longest to shortest. Origin sets are shared by uint32
// Set ID from the index/interner rather than stored per event.
type MapSlices struct {
	m            map[netip.Prefix][]index.Event
	lens4, lens6 []int // present lengths, descending
	base, end    int64
	bytes        int64
}

// NewMapSlices builds a B0' map-of-slices index over [base, end) from changes.
// It counts events per prefix first, allocates each slice with exact capacity,
// and appends events in time order, dropping consecutive no-op repeats.
func NewMapSlices(base, end int64, changes []reduce.Change) *MapSlices {
	ms, bytes := MeasureBytes(func() *MapSlices {
		type prefixMeta struct {
			count   int
			lastSet uint32
		}
		counts := make(map[netip.Prefix]prefixMeta)
		for i := range changes {
			c := &changes[i]
			if !c.Prefix.IsValid() || int64(c.T) < base || int64(c.T) >= end {
				continue
			}
			p := c.Prefix.Masked()
			st := counts[p]
			if c.Set == st.lastSet {
				continue
			}
			st.count++
			st.lastSet = c.Set
			counts[p] = st
		}

		m := make(map[netip.Prefix][]index.Event, len(counts))
		var present4 [33]bool
		var present6 [129]bool
		for p, st := range counts {
			if st.count == 0 {
				continue
			}
			m[p] = make([]index.Event, 0, st.count)
			if p.Addr().Is4() {
				present4[p.Bits()] = true
			} else {
				present6[p.Bits()] = true
			}
		}

		for i := range changes {
			c := &changes[i]
			if !c.Prefix.IsValid() || int64(c.T) < base || int64(c.T) >= end {
				continue
			}
			p := c.Prefix.Masked()
			ev, ok := m[p]
			if !ok {
				continue
			}
			if len(ev) == 0 && c.Set == 0 {
				continue
			}
			if len(ev) > 0 && ev[len(ev)-1].Set == c.Set {
				continue
			}
			m[p] = append(ev, index.Event{
				T:   uint32(int64(c.T) - base), //nolint:gosec // verified in [base, end)
				Set: c.Set,
			})
		}

		var lens4, lens6 []int
		for l := 32; l >= 0; l-- {
			if present4[l] {
				lens4 = append(lens4, l)
			}
		}
		for l := 128; l >= 0; l-- {
			if present6[l] {
				lens6 = append(lens6, l)
			}
		}

		return &MapSlices{
			m:     m,
			lens4: lens4,
			lens6: lens6,
			base:  base,
			end:   end,
		}
	})
	ms.bytes = bytes
	return ms
}

// Bytes returns the retained heap bytes measured across construction.
func (m *MapSlices) Bytes() int64 { return m.bytes }

// Lookup returns the longest announced prefix covering ip at Unix second t.
// It probes only present prefix lengths from longest to shortest using
// binary search; the first announced state wins.
func (m *MapSlices) Lookup(ip netip.Addr, t int64) (oracle.Answer, error) {
	if t < m.base || t >= m.end {
		return oracle.Answer{}, index.ErrOutsideWindow
	}
	if !ip.IsValid() {
		return oracle.Answer{}, index.ErrInvalidAddr
	}
	ip = ip.Unmap().WithZone("")
	rel := uint32(t - m.base) //nolint:gosec // verified in [base, end)

	lens := m.lens6
	if ip.Is4() {
		lens = m.lens4
	}
	for _, l := range lens {
		pfx := netip.PrefixFrom(ip, l).Masked()
		ev := m.m[pfx]
		if len(ev) == 0 {
			continue
		}
		lo, hi := 0, len(ev)
		for lo < hi {
			mid := lo + (hi-lo)/2
			if ev[mid].T <= rel {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo == 0 {
			continue
		}
		e := ev[lo-1]
		if e.Set == 0 {
			continue
		}
		until := m.end
		if lo < len(ev) {
			until = m.base + int64(ev[lo].T)
		}
		return oracle.Answer{
			Found:  true,
			Prefix: pfx,
			Set:    e.Set,
			Since:  m.base + int64(e.T),
			End:    until,
		}, nil
	}
	return oracle.Answer{}, nil
}
