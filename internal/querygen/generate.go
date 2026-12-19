package querygen

import (
	"cmp"
	"encoding/binary"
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
//
// This is the pre-registered headline mix, and "uniform over announced space"
// is defined as uniform over announced prefixes, then over the addresses of
// the prefix (FAIRNESS item 12): it weights long prefixes, and it has almost
// no misses. GenerateMisses is the supplementary miss-heavy mix.
func Generate(ix *index.Index, seed int64, n int) []oracle.Query {
	qs, _ := GenerateLabelled(ix, seed, n)
	return qs
}

// Component is the part of the headline mix a query was drawn from.
type Component uint8

// The three components of Generate's mix.
const (
	Announced Component = iota // 70%: uniform over announced prefixes
	Nested                     // 20%: the 1,000 most nested prefixes
	Churned                    // 10%: the 1,000 prefixes with the most events
)

// String names the component as reports do.
func (c Component) String() string {
	return [...]string{"announced (70%)", "most nested (20%)", "most events (10%)"}[c]
}

// GenerateLabelled is Generate that also returns, per query, the component
// it was drawn from. The queries are exactly Generate's.
func GenerateLabelled(ix *index.Index, seed int64, n int) ([]oracle.Query, []Component) {
	if ix == nil || len(ix.Prefixes) == 0 || ix.End <= ix.Base || n <= 0 {
		return nil, nil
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
		return nil, nil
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
	comp := make([]Component, n)
	for i := range qs {
		var p netip.Prefix
		switch r := rng.IntN(10); {
		case r < 7:
			p = announced[rng.IntN(len(announced))]
		case r < 9:
			p, comp[i] = nested[rng.IntN(len(nested))], Nested
		default:
			p, comp[i] = churned[rng.IntN(len(churned))], Churned
		}
		qs[i] = oracle.Query{
			IP: addrIn(rng, p),
			T:  ix.Base + rng.Int64N(span),
		}
	}
	return qs, comp
}

// MissShare is the share of misses in the supplementary miss-heavy mix.
const MissShare = 0.5

// missTries bounds the rejection sampling of one miss.
const missTries = 1000

// GenerateMisses returns the supplementary miss-heavy mix, labelled as such
// wherever it is reported; the headline mix is Generate's 70/20/10. Every
// second query (MissShare) is a miss: an IPv4 address drawn uniformly from
// the whole IPv4 space with a time uniform over the window, redrawn until no
// prefix announced at that time covers it (the index answers not found). The
// other queries are Generate's with the same seed. Deterministic in (ix,
// seed). The data is IPv4-only, so misses are IPv4 too. A miss that is not
// found in missTries draws keeps the last draw, which may be a hit.
func GenerateMisses(ix *index.Index, seed int64, n int) []oracle.Query {
	qs := Generate(ix, seed, n)
	if qs == nil {
		return nil
	}
	s1 := uint64(seed) ^ 0x6a09e667f3bcc909                 //nolint:gosec // seed bit pattern
	rng := rand.New(rand.NewPCG(s1, s1^0xbb67ae8584caa73b)) //nolint:gosec // reproducible, not secret
	span := ix.End - ix.Base
	for i := 1; i < len(qs); i += 2 {
		for range missTries {
			qs[i] = oracle.Query{IP: netip.AddrFrom4(randV4(rng)), T: ix.Base + rng.Int64N(span)}
			if r, err := ix.Lookup(qs[i].IP, qs[i].T); err == nil && !r.Found {
				break
			}
		}
	}
	return qs
}

func randV4(rng *rand.Rand) [4]byte {
	var a [4]byte
	binary.BigEndian.PutUint32(a[:], rng.Uint32())
	return a
}
