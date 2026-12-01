package querygen

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

func TestDifferential(t *testing.T) {
	const base, end = 1000, 2000
	changes := []reduce.Change{
		{T: base, Prefix: netip.MustParsePrefix("10.0.0.0/9"), Set: 1},
		{T: base, Prefix: netip.MustParsePrefix("2001:db8::/33"), Set: 1},
		{T: 1500, Prefix: netip.MustParsePrefix("192.0.2.7/32"), Set: 2},
		{T: 1600, Prefix: netip.MustParsePrefix("192.0.2.7/32"), Set: 0},
		{T: 1700, Prefix: netip.MustParsePrefix("198.51.100.0/24"), Set: 0}, // never announced
	}
	qs, err := Differential(1, base, end, changes, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(qs) != 1000 {
		t.Fatalf("%d queries", len(qs))
	}
	hits := make(map[netip.Prefix]int)
	for i, q := range qs {
		boundary := false
		for _, c := range changes {
			if c.Prefix.Contains(q.IP) {
				hits[c.Prefix]++
				boundary = boundary || int64(c.T) == q.T && c.T > base
			}
		}
		if q.T < base || q.T >= end {
			t.Errorf("query %d: time %d outside the window", i, q.T)
		}
		if i%10 == 0 && !boundary {
			t.Errorf("query %d, %v, is not on a change after base", i, q)
		}
	}
	if n := hits[changes[4].Prefix]; n == 0 || n > 100 {
		t.Errorf("%d queries for the prefix that is only withdrawn", n)
	}
	for _, c := range changes[:3] {
		if hits[c.Prefix] < 100 {
			t.Errorf("only %d queries in %v", hits[c.Prefix], c.Prefix)
		}
	}
	again, err := Differential(1, base, end, changes, 1000)
	if err != nil {
		t.Fatal(err)
	}
	other, err := Differential(2, base, end, changes, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(qs, again) || slices.Equal(qs, other) {
		t.Error("queries must depend on the seed and nothing else")
	}
}

func TestDifferentialErrors(t *testing.T) {
	c := []reduce.Change{{T: 10, Prefix: netip.MustParsePrefix("10.0.0.0/8")}}
	if _, err := Differential(1, 10, 20, c, 5); err == nil {
		t.Error("nothing announced: want error")
	}
	if _, err := Differential(1, 10, 10, c, 5); err == nil {
		t.Error("empty window: want error")
	}
}
