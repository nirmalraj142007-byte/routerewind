package baseline

import (
	"errors"
	"fmt"
	"net/netip"

	"github.com/gaissmai/bart"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/metrics"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// GuardSample is how many events the B2 memory guard builds before it
// projects the total.
const GuardSample = 10_000

// BudgetFraction is the share of GOMEMLIMIT (or of physical RAM when no limit
// is set) that B2 may use when NewPerEvent is given budget 0.
const BudgetFraction = 0.6

// ErrOverBudget is returned (wrapped in an *OverBudgetError) when the
// projected memory of B2 or B2b exceeds its budget.
var ErrOverBudget = errors.New("baseline: over memory budget")

// OverBudgetError carries the guard's projection. The projection is
// extrapolated from a sample, not measured.
type OverBudgetError struct {
	Struct    string // "B2" or "B2b k=<k>"
	Projected int64  // bytes, extrapolated
	Budget    int64  // bytes
	From      string
	Sampled   int // events the per-event growth was measured over
	Events    int // events in all
}

func (e *OverBudgetError) Error() string {
	of := "given by the caller"
	if e.From != "caller" {
		of = fmt.Sprintf("%.0f%% of %s", BudgetFraction*100, e.From)
	}
	return fmt.Sprintf("baseline: %s projected %.1f MB (extrapolated from %d of %d events) exceeds the budget of %.1f MB (%s)",
		e.Struct, float64(e.Projected)/1e6, e.Sampled, e.Events, float64(e.Budget)/1e6, of)
}

func (e *OverBudgetError) Unwrap() error { return ErrOverBudget }

// PerEvent is baseline B2: one persistent bart version per event (path
// copying through InsertPersist and DeletePersist), each mapping the prefixes
// announced after that event to their current event in the shared log.
//
// Of several versions at one second only the last can be selected by a time,
// so only that one is kept, as B2b keeps only selectable checkpoints; the
// versions in between are still built, one per event, and become garbage.
type PerEvent struct {
	eventLog
	setTable

	versions []*bart.Table[uint32]
	times    []uint32 // times[i] (seconds since base) of versions[i]; strictly increasing
}

// NewPerEvent builds B2 over [base, end). sets are the origin sets the Set
// values refer to.
//
// Memory guard: before building everything it builds the first GuardSample
// events that make copies, measures the live-heap growth per event, and
// projects the total for all events. If the projection exceeds budget it
// returns an *OverBudgetError (errors.Is ErrOverBudget) and frees what it
// built. The events of the first second are left out of the sample: no
// version is retained among them, so they are built in place (they are a
// window's baseline, over a million at one second, and would hide the cost of
// a copy). budget 0 means BudgetFraction of GOMEMLIMIT or of physical RAM; a
// negative budget turns the guard off, so that a build can be timed without
// the guard's forced collections.
func NewPerEvent(base, end int64, changes []reduce.Change, sets [][]uint32, budget int64) (*PerEvent, error) {
	from := "caller"
	if budget == 0 {
		var err error
		if budget, from, err = metrics.MemoryBudget(BudgetFraction); err != nil {
			return nil, fmt.Errorf("baseline: B2 budget: %w", err)
		}
	}
	guard := budget > 0
	var start uint64
	if guard {
		start = metrics.HeapAlloc()
	}

	log, prefixes := newEventLog(base, end, changes)
	pe := &PerEvent{eventLog: log, setTable: newSetTable(sets)}
	ev := pe.ev
	nv := 0
	for i := range ev {
		if i == 0 || ev[i].T != ev[i-1].T {
			nv++
		}
	}
	pe.versions = make([]*bart.Table[uint32], 0, nv)
	pe.times = make([]uint32, 0, nv)

	cur := new(bart.Table[uint32])
	persist := false // a retained version shares cur's nodes
	first := 0       // events of the first second
	for first < len(ev) && ev[first].T == ev[0].T {
		first++
	}
	sampleEnd := min(first+GuardSample, len(ev))
	var afterFirst uint64
	for i := range ev {
		p := prefixes[pe.pfx[i]]
		switch {
		case !persist && ev[i].Set == 0:
			cur.Delete(p)
		case !persist:
			cur.Insert(p, uint32(i)) //nolint:gosec // event count fits uint32
		case ev[i].Set == 0:
			cur = cur.DeletePersist(p)
		default:
			cur = cur.InsertPersist(p, uint32(i)) //nolint:gosec // event count fits uint32
		}
		if i+1 == len(ev) || ev[i+1].T != ev[i].T {
			pe.versions = append(pe.versions, cur)
			pe.times = append(pe.times, ev[i].T)
			persist = true
		}
		if !guard {
			continue
		}
		if i+1 == first && sampleEnd > first {
			afterFirst = metrics.HeapAlloc()
		}
		if i+1 == sampleEnd && sampleEnd > first && sampleEnd < len(ev) {
			now := metrics.HeapAlloc()
			sampled := sampleEnd - first
			perEvent := float64(int64(now)-int64(afterFirst)) / float64(sampled)                //nolint:gosec // heap sizes fit int64
			projected := int64(now) - int64(start) + int64(perEvent*float64(len(ev)-sampleEnd)) //nolint:gosec // heap sizes fit int64
			if projected > budget {
				return nil, &OverBudgetError{Struct: "B2", Projected: projected, Budget: budget, From: from, Sampled: sampled, Events: len(ev)}
			}
		}
	}
	return pe, nil
}

// Versions returns the number of retained versions.
func (pe *PerEvent) Versions() int { return len(pe.versions) }

// Lookup binary-searches the last version at or before t and returns the most
// specific prefix announced in it that covers ip.
func (pe *PerEvent) Lookup(ip netip.Addr, t int64) (oracle.Answer, error) {
	if t < pe.base || t >= pe.end {
		return oracle.Answer{}, index.ErrOutsideWindow
	}
	if !ip.IsValid() {
		return oracle.Answer{}, index.ErrInvalidAddr
	}
	ip = ip.Unmap().WithZone("")
	rel := uint32(t - pe.base) //nolint:gosec // in [base, end)

	lo, hi := 0, len(pe.times)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if pe.times[mid] <= rel {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == 0 {
		return oracle.Answer{}, nil // before the first event
	}
	evIdx, ok := pe.versions[lo-1].Lookup(ip)
	if !ok {
		return oracle.Answer{}, nil
	}
	return pe.answer(evIdx), nil
}
