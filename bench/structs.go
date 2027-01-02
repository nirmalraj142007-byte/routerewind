package bench

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/gaissmai/bart"

	"github.com/nirmalraj142007-byte/routerewind/internal/baseline"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/metrics"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
)

// Lookup answers one query with the most specific announced prefix and its
// origin ASNs. Every structure resolves its answer to ASNs inside Lookup
// (FAIRNESS item 7), and every one is called through this function type, so
// all pay the same indirect call.
type Lookup func(ip netip.Addr, t int64) (prefix netip.Prefix, origins []uint32, found bool)

// IndexNote labels every memory figure of the index. Figures up to
// 2026-12-08 are of earlier layouts: before Phase 10 without the parent links,
// before Phase 12 without the peer counts.
const IndexNote = "final layout: parent links (4 B per prefix) and peer counts (1 B per event) included"

// Structure is one benchmarked structure.
type Structure struct {
	Name    string
	MaxDays int  // largest size it runs at; 0 for every size
	Exact   bool // answers must equal the index's (B3 answers from a snapshot)
	Note    string
	Guarded bool // Build can refuse with baseline.ErrOverBudget
	build   func(in *Input, guard bool) (any, Lookup, error)
}

// B2Days is the largest size B2 runs at (R43: 1 and 3 days only).
const B2Days = 3

// Structures returns every structure, the index first.
func Structures() []Structure {
	ss := []Structure{
		{Name: "rr", Exact: true, Note: IndexNote, build: buildIndex},
		{Name: "b0p", Exact: true, build: func(in *Input, _ bool) (any, Lookup, error) {
			ms := baseline.NewMapSlices(in.Base, in.End, in.Changes, in.Sets)
			return ms, func(ip netip.Addr, t int64) (netip.Prefix, []uint32, bool) {
				a, _ := ms.Lookup(ip, t)
				return a.Prefix, ms.Origins(a.Set), a.Found
			}, nil
		}},
		{Name: "b0map32", Exact: true, Note: "B0' with one uint32-keyed map per IPv4 prefix length (audit A9)", build: func(in *Input, _ bool) (any, Lookup, error) {
			m := baseline.NewMap32(in.Base, in.End, in.Changes, in.Sets)
			return m, func(ip netip.Addr, t int64) (netip.Prefix, []uint32, bool) {
				a, _ := m.Lookup(ip, t)
				return a.Prefix, m.Origins(a.Set), a.Found
			}, nil
		}},
		{Name: "b0trie", Exact: true, Note: "rr's bart trie and parent links over one plain slice per prefix; no peer counts (audit A9)", build: func(in *Input, _ bool) (any, Lookup, error) {
			tr := baseline.NewTrie(in.Base, in.End, in.Changes, in.Sets)
			return tr, func(ip netip.Addr, t int64) (netip.Prefix, []uint32, bool) {
				a, _ := tr.Lookup(ip, t)
				return a.Prefix, tr.Origins(a.Set), a.Found
			}, nil
		}},
	}
	for _, k := range []int{1_000, 10_000, 100_000, 1_000_000} {
		ss = append(ss, Structure{Name: fmt.Sprintf("b2b-k%d", k), Exact: true, Guarded: true, build: func(in *Input, guard bool) (any, Lookup, error) {
			cp, err := baseline.NewCheckpointBudget(in.Base, in.End, in.Changes, in.Sets, k, guardBudget(guard))
			if err != nil {
				return nil, nil, err
			}
			return cp, func(ip netip.Addr, t int64) (netip.Prefix, []uint32, bool) {
				a, _ := cp.Lookup(ip, t)
				return a.Prefix, cp.Origins(a.Set), a.Found
			}, nil
		}})
	}
	ss = append(ss,
		Structure{Name: "b2", MaxDays: B2Days, Exact: true, Guarded: true, build: func(in *Input, guard bool) (any, Lookup, error) {
			pe, err := baseline.NewPerEvent(in.Base, in.End, in.Changes, in.Sets, guardBudget(guard))
			if err != nil {
				return nil, nil, err
			}
			return pe, func(ip netip.Addr, t int64) (netip.Prefix, []uint32, bool) {
				a, _ := pe.Lookup(ip, t)
				return a.Prefix, pe.Origins(a.Set), a.Found
			}, nil
		}},
		Structure{Name: "b3daily", Note: "answers from the day's median-sized dump (CAIDA rule), not exact", build: func(in *Input, _ bool) (any, Lookup, error) {
			snaps := make([]*baseline.Snapshot, len(in.Daily))
			for i, d := range in.Daily {
				snaps[i] = baseline.SnapshotFromTable(d.At, d.Prefixes, d.Sets)
			}
			s := baseline.NewSeries(snaps, baseline.Daily, in.Sets)
			return s, func(ip netip.Addr, t int64) (netip.Prefix, []uint32, bool) {
				a, _ := s.Lookup(ip, t)
				return a.Prefix, s.Origins(a.Set), a.Found
			}, nil
		}},
	)
	return ss
}

// Select returns the named structures, comma-separated, in the order given; an
// empty list means all of them. A session that interleaves structures gives
// each process another order.
func Select(names string) ([]Structure, error) {
	all := Structures()
	if names == "" {
		return all, nil
	}
	var out []Structure
	for n := range strings.SplitSeq(names, ",") {
		i := slices.IndexFunc(all, func(s Structure) bool { return s.Name == strings.TrimSpace(n) })
		if i < 0 {
			return nil, fmt.Errorf("bench: unknown structure %q", n)
		}
		out = append(out, all[i])
	}
	return out, nil
}

// Reference answers qs with an index that is built for it and then dropped:
// what Check compares the others with when the index does not run first.
func Reference(in *Input, qs []oracle.Query) ([]Answer, error) {
	_, l, err := buildIndex(in, false)
	if err != nil {
		return nil, err
	}
	return Record(l, qs), nil
}

// guardBudget is the budget B2 and B2b are built with: the default (60% of
// GOMEMLIMIT or of physical RAM), or none.
func guardBudget(guard bool) int64 {
	if guard {
		return 0
	}
	return -1
}

func buildIndex(in *Input, _ bool) (any, Lookup, error) {
	ix, err := index.Build(in.Base, in.End, in.Changes, in.Sets, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("bench: %w", err)
	}
	return ix, func(ip netip.Addr, t int64) (netip.Prefix, []uint32, bool) {
		r, _ := ix.Lookup(ip, t)
		return r.Prefix, r.Origins, r.Found
	}, nil
}

// Runs reports whether s runs at the given size.
func (s Structure) Runs(days int) bool { return s.MaxDays == 0 || days <= s.MaxDays }

// Build builds s without measuring it. guard false turns the memory guard
// off, so a timed build pays no forced collections; call it only after a
// guarded build of the same input succeeded.
func (s Structure) Build(in *Input, guard bool) (any, Lookup, error) {
	return s.build(in, guard)
}

// Built is a structure built and measured.
type Built struct {
	Structure
	Value  any
	Lookup Lookup
	Bytes  int64 // retained heap bytes, metrics.MeasureBytes
}

// Measure builds s from in (with the memory guard on) and measures its retained
// heap bytes with metrics.MeasureBytes, the one helper used for every
// structure. The set table is included (see SetTableBytes).
func (s Structure) Measure(in *Input) (*Built, error) {
	var l Lookup
	var berr error
	v, n, err := metrics.MeasureBytes(func() any {
		var v any
		v, l, berr = s.build(in, true)
		return v
	})
	if berr != nil {
		return nil, berr
	}
	if err != nil {
		return nil, fmt.Errorf("bench: %s: %w", s.Name, err)
	}
	return &Built{Structure: s, Value: v, Lookup: l, Bytes: n}, nil
}

// Events is E: the number of non-redundant events in the input, the index's
// len(Ev), which every bytes/event figure divides by.
func Events(in *Input) int {
	last := make(map[netip.Prefix]uint32)
	e := 0
	for _, c := range in.Changes {
		if c.Set != last[c.Prefix] {
			e++
			last[c.Prefix] = c.Set
		}
	}
	return e
}

// SetTableBytes measures the flat set table (offsets and ASNs) that every
// structure holds one copy of, so a reader can subtract it.
func SetTableBytes(in *Input) (int64, error) {
	type table struct{ off, asns []uint32 }
	_, n, err := metrics.MeasureBytes(func() table {
		var t table
		t.off = append(make([]uint32, 0, len(in.Sets)+1), 0)
		for _, s := range in.Sets {
			t.asns = append(t.asns, s...)
			t.off = append(t.off, uint32(len(t.asns))) //nolint:gosec // ASN count fits uint32
		}
		t.asns = slices.Clip(t.asns)
		return t
	})
	if err != nil {
		return 0, fmt.Errorf("bench: set table: %w", err)
	}
	return n, nil
}

// LPMBytes measures bart's own size for the input's full prefix set: the
// live-heap growth of building only the LPM table, as index.Build builds it
// (every prefix of the input, in sorted order, mapped to its id). For DDR-2.
func LPMBytes(in *Input) (bytes int64, prefixes int, err error) {
	seen := make(map[netip.Prefix]bool)
	var ps []netip.Prefix
	for _, c := range in.Changes {
		if !seen[c.Prefix] {
			seen[c.Prefix] = true
			ps = append(ps, c.Prefix)
		}
	}
	slices.SortFunc(ps, func(a, b netip.Prefix) int {
		if c := a.Addr().Compare(b.Addr()); c != 0 {
			return c
		}
		return a.Bits() - b.Bits()
	})
	_, n, err := metrics.MeasureBytes(func() *bart.Table[uint32] {
		t := new(bart.Table[uint32])
		for id, p := range ps {
			t.Insert(p, uint32(id)) //nolint:gosec // prefix count fits uint32
		}
		return t
	})
	if err != nil {
		return 0, 0, fmt.Errorf("bench: LPM: %w", err)
	}
	return n, len(ps), nil
}

// Answer is a Lookup's result, its origins copied.
type Answer struct {
	Prefix  netip.Prefix
	Origins []uint32
	Found   bool
}

// Record answers qs with l, keeping copies so l's structure can be freed.
func Record(l Lookup, qs []oracle.Query) []Answer {
	out := make([]Answer, len(qs))
	for i, q := range qs {
		p, o, f := l(q.IP, q.T)
		out[i] = Answer{Prefix: p, Origins: slices.Clone(o), Found: f}
	}
	return out
}

// Check counts the queries on which l differs from want (prefix, origins or
// found) and describes the first.
func Check(want []Answer, l Lookup, qs []oracle.Query) (mismatches int, first string) {
	for i, q := range qs {
		p, o, f := l(q.IP, q.T)
		w := want[i]
		if f != w.Found || p != w.Prefix || !slices.Equal(o, w.Origins) {
			if mismatches == 0 {
				first = fmt.Sprintf("%v at %d: want %+v, got (%v, %v, %v)", q.IP, q.T, w, p, o, f)
			}
			mismatches++
		}
	}
	return mismatches, first
}
