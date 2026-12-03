package baseline

import (
	"cmp"
	"net/netip"
	"slices"

	"github.com/gaissmai/bart"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

type cpEvent struct {
	T       uint32
	Prefix  netip.Prefix
	Set     uint32
	NextIdx int32
}

type cpPoint struct {
	t   int64
	idx int
	tbl *bart.Table[uint32]
}

// Checkpoint is baseline B2b: persistent bart.Table snapshots retained every k
// events, paired with a replay scan of the intervening events at lookup time.
type Checkpoint struct {
	base, end int64
	k         int
	events    []cpEvent
	points    []cpPoint
	bytes     int64
}

// NewCheckpoint builds a B2b checkpoint-plus-replay structure over [base, end),
// retaining a persistent bart table every k non-redundant events. Intermediate
// persistent versions are dropped.
func NewCheckpoint(base, end int64, changes []reduce.Change, k int) *Checkpoint {
	if k < 1 {
		k = 1
	}
	cp, bytes := MeasureBytes(func() *Checkpoint {
		ordered := changes
		if !slices.IsSortedFunc(ordered, func(a, b reduce.Change) int { return cmp.Compare(a.T, b.T) }) {
			ordered = slices.Clone(changes)
			slices.SortStableFunc(ordered, func(a, b reduce.Change) int { return cmp.Compare(a.T, b.T) })
		}

		type state struct {
			lastSet uint32
			lastIdx int32
			seen    bool
		}
		perPfx := make(map[netip.Prefix]state)
		events := make([]cpEvent, 0, len(ordered))
		for i := range ordered {
			c := &ordered[i]
			if !c.Prefix.IsValid() || int64(c.T) < base || int64(c.T) >= end {
				continue
			}
			p := c.Prefix.Masked()
			st := perPfx[p]
			if c.Set == st.lastSet {
				continue
			}
			idx := int32(len(events)) //nolint:gosec // event count fits int32
			if st.seen {
				events[st.lastIdx].NextIdx = idx
			}
			events = append(events, cpEvent{
				T:       c.T,
				Prefix:  p,
				Set:     c.Set,
				NextIdx: -1,
			})
			perPfx[p] = state{lastSet: c.Set, lastIdx: idx, seen: true}
		}

		numPoints := 1 + len(events)/k
		points := make([]cpPoint, 0, numPoints)
		cur := new(bart.Table[uint32])
		points = append(points, cpPoint{t: base, idx: 0, tbl: cur})

		for i := range events {
			ev := &events[i]
			if ev.Set == 0 {
				cur = cur.DeletePersist(ev.Prefix)
			} else {
				cur = cur.InsertPersist(ev.Prefix, uint32(i)) //nolint:gosec // i >= 0
			}
			if (i+1)%k == 0 {
				points = append(points, cpPoint{
					t:   int64(ev.T),
					idx: i + 1,
					tbl: cur,
				})
			}
		}

		return &Checkpoint{
			base:   base,
			end:    end,
			k:      k,
			events: events,
			points: points,
		}
	})
	cp.bytes = bytes
	return cp
}

// Bytes returns the retained heap bytes measured across construction.
func (c *Checkpoint) Bytes() int64 { return c.bytes }

// Lookup binary-searches the last checkpoint at or before t, scans events from
// that checkpoint up to t recording overrides per prefix length for prefixes
// containing ip, and returns the most specific announced prefix.
func (c *Checkpoint) Lookup(ip netip.Addr, t int64) (oracle.Answer, error) {
	if t < c.base || t >= c.end {
		return oracle.Answer{}, index.ErrOutsideWindow
	}
	if !ip.IsValid() {
		return oracle.Answer{}, index.ErrInvalidAddr
	}
	ip = ip.Unmap().WithZone("")

	// Binary search the last checkpoint with point.t <= t.
	lo, hi := 0, len(c.points)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if c.points[mid].t <= t {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	pt := &c.points[lo-1]

	// Scan events from checkpoint up to t, keeping only prefixes containing ip.
	var overrides [129]uint32 // 1-based event index (evIdx + 1) by prefix length
	maxBit, minBit := -1, 129
	for j := pt.idx; j < len(c.events) && int64(c.events[j].T) <= t; j++ {
		ev := &c.events[j]
		if ev.Prefix.Contains(ip) {
			bits := ev.Prefix.Bits()
			overrides[bits] = uint32(j) + 1 //nolint:gosec // j >= 0
			if bits > maxBit {
				maxBit = bits
			}
			if bits < minBit {
				minBit = bits
			}
		}
	}

	host := netip.PrefixFrom(ip, ip.BitLen())
	if maxBit < 0 {
		_, evIdx, ok := pt.tbl.LookupPrefixLPM(host)
		if !ok {
			return oracle.Answer{}, nil
		}
		return c.answer(evIdx), nil
	}

	// Merge overrides (longest first) with checkpoint supernets (longest first).
	prevL := ip.BitLen() + 1
	for _, supIdx := range pt.tbl.Supernets(host) {
		supBits := c.events[supIdx].Prefix.Bits()
		if ans, ok := c.firstOverride(overrides[:], prevL-1, max(supBits+1, minBit), maxBit); ok {
			return ans, nil
		}
		if ov := overrides[supBits]; ov != 0 {
			if c.events[ov-1].Set != 0 {
				return c.answer(ov - 1), nil
			}
		} else {
			return c.answer(supIdx), nil
		}
		prevL = supBits
	}
	if ans, ok := c.firstOverride(overrides[:], prevL-1, minBit, maxBit); ok {
		return ans, nil
	}
	return oracle.Answer{}, nil
}

func (c *Checkpoint) firstOverride(overrides []uint32, hi, lo, maxBit int) (oracle.Answer, bool) {
	hi = min(hi, maxBit)
	for l := hi; l >= lo; l-- {
		if ov := overrides[l]; ov != 0 {
			if c.events[ov-1].Set != 0 {
				return c.answer(ov - 1), true
			}
		}
	}
	return oracle.Answer{}, false
}

func (c *Checkpoint) answer(evIdx uint32) oracle.Answer {
	ev := &c.events[evIdx]
	until := c.end
	if ev.NextIdx >= 0 {
		until = int64(c.events[ev.NextIdx].T)
	}
	return oracle.Answer{
		Found:  true,
		Prefix: ev.Prefix,
		Set:    ev.Set,
		Since:  int64(ev.T),
		End:    until,
	}
}
