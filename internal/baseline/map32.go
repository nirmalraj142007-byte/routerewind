package baseline

import (
	"encoding/binary"
	"net/netip"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// Map32 is baseline B0-map32: B0' with cheaper keys (audit A9). IPv4 has one
// map per prefix length present, keyed by the masked address as a uint32, so
// a probe masks and hashes 4 bytes where B0' builds and hashes a netip.Prefix.
// Lengths are still probed one by one, longest first. IPv6 is as in B0'.
type Map32 struct {
	setTable
	v4        []len4 // longest first
	v6        map[netip.Prefix][]index.Event
	lens6     []int // present lengths, descending
	base, end int64
}

// len4 holds the IPv4 prefixes of one length.
type len4 struct {
	mask uint32
	bits int
	m    map[uint32][]index.Event
}

// NewMap32 builds a B0-map32 over [base, end) from changes, whose Set values
// refer to sets.
func NewMap32(base, end int64, changes []reduce.Change, sets [][]uint32) *Map32 {
	tls := timelines(base, end, changes)
	var n4 [33]int
	var n6 [129]int
	total6 := 0
	for _, tl := range tls {
		if tl.pfx.Addr().Is4() {
			n4[tl.pfx.Bits()]++
		} else {
			n6[tl.pfx.Bits()]++
			total6++
		}
	}
	m := &Map32{setTable: newSetTable(sets), v6: make(map[netip.Prefix][]index.Event, total6), base: base, end: end}
	var of4 [33]map[uint32][]index.Event
	for l := 32; l >= 0; l-- {
		if n4[l] > 0 {
			of4[l] = make(map[uint32][]index.Event, n4[l])
			m.v4 = append(m.v4, len4{mask: ^uint32(0) << (32 - l), bits: l, m: of4[l]})
		}
	}
	for l := 128; l >= 0; l-- {
		if n6[l] > 0 {
			m.lens6 = append(m.lens6, l)
		}
	}
	for _, tl := range tls {
		if tl.pfx.Addr().Is4() {
			a := tl.pfx.Addr().As4()
			of4[tl.pfx.Bits()][binary.BigEndian.Uint32(a[:])] = tl.ev
		} else {
			m.v6[tl.pfx] = tl.ev
		}
	}
	return m
}

// Lookup returns the longest announced prefix covering ip at Unix second t.
func (m *Map32) Lookup(ip netip.Addr, t int64) (oracle.Answer, error) {
	if t < m.base || t >= m.end {
		return oracle.Answer{}, index.ErrOutsideWindow
	}
	if !ip.IsValid() {
		return oracle.Answer{}, index.ErrInvalidAddr
	}
	ip = ip.Unmap()
	rel := uint32(t - m.base) //nolint:gosec // verified in [base, end)
	if !ip.Is4() {
		return m.lookup6(ip.WithZone(""), rel), nil
	}
	a := ip.As4()
	addr := binary.BigEndian.Uint32(a[:])
	for i := range m.v4 {
		l := &m.v4[i]
		ev, ok := l.m[addr&l.mask]
		if !ok {
			continue
		}
		if i := after(ev, rel); i > 0 && ev[i-1].Set != 0 {
			return answer(netip.PrefixFrom(ip, l.bits).Masked(), ev, i, m.base, m.end), nil
		}
	}
	return oracle.Answer{}, nil
}

func (m *Map32) lookup6(ip netip.Addr, rel uint32) oracle.Answer {
	for _, l := range m.lens6 {
		pfx := netip.PrefixFrom(ip, l).Masked()
		ev, ok := m.v6[pfx]
		if !ok {
			continue
		}
		if i := after(ev, rel); i > 0 && ev[i-1].Set != 0 {
			return answer(pfx, ev, i, m.base, m.end)
		}
	}
	return oracle.Answer{}
}
