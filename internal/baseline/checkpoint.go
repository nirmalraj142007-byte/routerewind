package baseline

import (
	"encoding/binary"
	"fmt"
	"net/netip"

	"github.com/gaissmai/bart"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/metrics"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

type cpPoint struct {
	t   uint32 // seconds since base
	idx uint32 // first log entry not applied to tbl
	tbl *bart.Table[uint32]
}

// Checkpoint is baseline B2b: persistent bart.Table snapshots retained every k
// events, paired with a replay scan of the intervening events at lookup time.
//
// The replay log is held in the index's layout (see eventLog): each logged
// event is the index's pointer-free 8-byte index.Event, with the prefix ID and
// the next link in two parallel uint32 arrays.
type Checkpoint struct {
	eventLog
	setTable

	points []cpPoint // strictly increasing t
}

// NewCheckpoint builds a B2b checkpoint-plus-replay structure over [base, end),
// retaining a persistent bart table every k non-redundant events. Intermediate
// persistent versions are dropped, and so is any checkpoint that no time can
// select: of several checkpoints at one second, a lookup always takes the
// last, so only that one is kept. sets are the origin sets the Set values
// refer to; Origins resolves them.
func NewCheckpoint(base, end int64, changes []reduce.Change, sets [][]uint32, k int) *Checkpoint {
	c, err := NewCheckpointBudget(base, end, changes, sets, k, -1)
	if err != nil {
		panic(err) // unreachable: only the guard fails, and it is off
	}
	return c
}

// guardCheckpoints is how many checkpoints after the first second the B2b
// memory guard builds before it projects the total.
const guardCheckpoints = 10

// NewCheckpointBudget is NewCheckpoint with B2's memory guard (NewPerEvent):
// after the first second and then guardCheckpoints checkpoints (at least
// GuardSample events), it measures the live-heap growth per event, projects
// the total for all events and returns an *OverBudgetError if that exceeds
// budget. A log that ends before the sample does is built without a
// projection: it holds at most guardCheckpoints checkpoints after the first
// second, each at most one whole table. budget 0 means BudgetFraction of
// GOMEMLIMIT or of physical RAM; a negative budget turns the guard, and its
// forced collections, off.
func NewCheckpointBudget(base, end int64, changes []reduce.Change, sets [][]uint32, k int, budget int64) (*Checkpoint, error) {
	k = max(k, 1)
	from := "caller"
	if budget == 0 {
		var err error
		if budget, from, err = metrics.MemoryBudget(BudgetFraction); err != nil {
			return nil, fmt.Errorf("baseline: B2b budget: %w", err)
		}
	}
	guard := budget > 0
	var start, afterFirst uint64
	if guard {
		start = metrics.HeapAlloc()
	}
	log, prefixes := newEventLog(base, end, changes)
	first := 0 // events of the first second
	for first < len(log.ev) && log.ev[first].T == log.ev[0].T {
		first++
	}
	sampleEnd := first + max(GuardSample, guardCheckpoints*k)
	guard = guard && sampleEnd < len(log.ev)
	c := &Checkpoint{eventLog: log, setTable: newSetTable(sets)}

	c.points = make([]cpPoint, 0, 1+len(c.ev)/k)
	cur := new(bart.Table[uint32])
	c.addPoint(cpPoint{t: 0, idx: 0, tbl: cur})
	for i := range c.ev {
		p := prefixes[c.pfx[i]]
		if c.ev[i].Set == 0 {
			cur = cur.DeletePersist(p)
		} else {
			cur = cur.InsertPersist(p, uint32(i)) //nolint:gosec // i >= 0
		}
		if (i+1)%k == 0 {
			c.addPoint(cpPoint{t: c.ev[i].T, idx: uint32(i + 1), tbl: cur}) //nolint:gosec // event count fits uint32
		}
		if !guard {
			continue
		}
		switch i + 1 {
		case first:
			afterFirst = metrics.HeapAlloc()
		case sampleEnd:
			now := metrics.HeapAlloc()
			sampled := sampleEnd - first
			perEvent := float64(int64(now)-int64(afterFirst)) / float64(sampled)                  //nolint:gosec // heap sizes fit int64
			projected := int64(now) - int64(start) + int64(perEvent*float64(len(c.ev)-sampleEnd)) //nolint:gosec // heap sizes fit int64
			if projected > budget {
				return nil, &OverBudgetError{Struct: fmt.Sprintf("B2b k=%d", k), Projected: projected, Budget: budget, From: from, Sampled: sampled, Events: len(c.ev)}
			}
		}
	}
	c.points = exact(c.points)
	return c, nil
}

// addPoint appends pt, replacing the last checkpoint if it has the same time:
// Lookup takes the last checkpoint at or before t, so that one could never be
// selected.
func (c *Checkpoint) addPoint(pt cpPoint) {
	if n := len(c.points); n > 0 && c.points[n-1].t == pt.t {
		c.points[n-1] = pt
		return
	}
	c.points = append(c.points, pt)
}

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
	rel := uint32(t - c.base) //nolint:gosec // in [base, end)

	var a [2]uint64
	v4 := ip.Is4()
	if v4 {
		a4 := ip.As4()
		a[0] = uint64(binary.BigEndian.Uint32(a4[:])) << 32
	} else {
		a16 := ip.As16()
		a = [2]uint64{binary.BigEndian.Uint64(a16[:8]), binary.BigEndian.Uint64(a16[8:])}
	}

	// Binary search the last checkpoint with point.t <= t.
	lo, hi := 0, len(c.points)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if c.points[mid].t <= rel {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	pt := &c.points[lo-1]

	// Nothing to replay: the checkpoint answers alone, without the per-length
	// scratch array below (FAIRNESS: no zeroing a lookup does not need).
	if int(pt.idx) >= len(c.ev) || c.ev[pt.idx].T > rel {
		evIdx, ok := pt.tbl.Lookup(ip)
		if !ok {
			return oracle.Answer{}, nil
		}
		return c.answer(evIdx), nil
	}

	// Scan events from checkpoint up to t, keeping only prefixes containing ip.
	var overrides [129]uint32 // 1-based event index (evIdx + 1) by prefix length
	maxBit, minBit := -1, 129
	for j := pt.idx; int(j) < len(c.ev) && c.ev[j].T <= rel; j++ {
		id := c.pfx[j]
		if c.covers(id, v4, a) {
			_, bits := c.bits(id)
			overrides[bits] = j + 1
			maxBit = max(maxBit, bits)
			minBit = min(minBit, bits)
		}
	}

	host := netip.PrefixFrom(ip, ip.BitLen())
	if maxBit < 0 {
		evIdx, ok := pt.tbl.Lookup(ip)
		if !ok {
			return oracle.Answer{}, nil
		}
		return c.answer(evIdx), nil
	}

	// Merge overrides (longest first) with checkpoint supernets (longest first).
	prevL := ip.BitLen() + 1
	for _, supIdx := range pt.tbl.Supernets(host) {
		_, supBits := c.bits(c.pfx[supIdx])
		if ans, ok := c.firstOverride(overrides[:], prevL-1, max(supBits+1, minBit), maxBit); ok {
			return ans, nil
		}
		if ov := overrides[supBits]; ov != 0 {
			if c.ev[ov-1].Set != 0 {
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
			if c.ev[ov-1].Set != 0 {
				return c.answer(ov - 1), true
			}
		}
	}
	return oracle.Answer{}, false
}
