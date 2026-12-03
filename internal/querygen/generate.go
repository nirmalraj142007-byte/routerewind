package querygen

import (
	"cmp"
	"math/rand/v2"
	"net/netip"
	"slices"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
)

const topBucketLimit = 1000

// Generate builds n queries over ix's window [Base, End) following the
// benchmark mix (blueprint §10):
//   - 70% address uniform inside a uniformly chosen announced prefix
//   - 20% address uniform inside one of the 1,000 most nested announced prefixes
//   - 10% address uniform inside one of the 1,000 announced prefixes with the most events
//
// Times are uniform in [Base, End). Output depends only on ix and seed.
func Generate(ix *index.Index, seed int64, n int) []oracle.Query {
	if ix == nil || len(ix.Prefixes) == 0 || ix.End <= ix.Base || n <= 0 {
		return nil
	}

	type candidate struct {
		pfx       netip.Prefix
		id        uint32
		events    uint32
		supernets int
	}

	items := make([]candidate, 0, len(ix.Prefixes))
	for id := range uint32(len(ix.Prefixes)) { //nolint:gosec // prefix count fits uint32
		evCount := ix.Off[id+1] - ix.Off[id]
		if evCount == 0 {
			continue
		}
		p := ix.Prefix(id)
		sup := 0
		for range ix.LPM.Supernets(p) {
			sup++
		}
		items = append(items, candidate{
			pfx:       p,
			id:        id,
			events:    evCount,
			supernets: sup,
		})
	}
	if len(items) == 0 {
		return nil
	}

	announced := make([]netip.Prefix, len(items))
	for i, it := range items {
		announced[i] = it.pfx
	}

	k := min(topBucketLimit, len(items))

	byNesting := slices.Clone(items)
	slices.SortFunc(byNesting, func(a, b candidate) int {
		if c := cmp.Compare(b.supernets, a.supernets); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	nested := make([]netip.Prefix, k)
	for i := range k {
		nested[i] = byNesting[i].pfx
	}

	byEvents := items
	slices.SortFunc(byEvents, func(a, b candidate) int {
		if c := cmp.Compare(b.events, a.events); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	churned := make([]netip.Prefix, k)
	for i := range k {
		churned[i] = byEvents[i].pfx
	}

	s1 := uint64(seed) //nolint:gosec // seed bit pattern
	s2 := s1 ^ 0x9e3779b97f4a7c15
	rng := rand.New(rand.NewPCG(s1, s2)) //nolint:gosec // reproducible, not secret

	span := ix.End - ix.Base
	qs := make([]oracle.Query, n)
	for i := range qs {
		var p netip.Prefix
		switch r := rng.IntN(10); {
		case r < 7:
			p = announced[rng.IntN(len(announced))]
		case r < 9:
			p = nested[rng.IntN(len(nested))]
		default:
			p = churned[rng.IntN(len(churned))]
		}
		qs[i] = oracle.Query{
			IP: addrIn(rng, p),
			T:  ix.Base + rng.Int64N(span),
		}
	}
	return qs
}
