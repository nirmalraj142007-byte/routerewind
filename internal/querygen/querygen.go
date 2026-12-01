// Package querygen generates seeded query workloads.
package querygen

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net/netip"

	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// Differential generates n queries for comparing the index with the oracle
// over the window [base, end). The same arguments give the same queries.
//
// One query in ten is at the exact time of a change after base, for a random
// address of the changed prefix (of a change at base when there are no later
// ones). The others are uniform: a random prefix of those announced at some
// time, a random address in it, a random second of the window.
func Differential(seed uint64, base, end int64, changes []reduce.Change, n int) ([]oracle.Query, error) {
	if end <= base {
		return nil, fmt.Errorf("querygen: bad window [%d, %d)", base, end)
	}
	seen := make(map[netip.Prefix]bool)
	var announced []netip.Prefix
	var boundaries []int // indexes of changes after base
	for i, c := range changes {
		if c.Set != 0 && !seen[c.Prefix] {
			seen[c.Prefix] = true
			announced = append(announced, c.Prefix)
		}
		if int64(c.T) > base {
			boundaries = append(boundaries, i)
		}
	}
	if len(announced) == 0 {
		return nil, errors.New("querygen: no announced prefixes")
	}

	rng := rand.New(rand.NewPCG(seed, 0)) //nolint:gosec // reproducible, not secret
	qs := make([]oracle.Query, n)
	for i := range qs {
		if i%10 == 0 {
			c := changes[rng.IntN(len(changes))]
			if len(boundaries) > 0 {
				c = changes[boundaries[rng.IntN(len(boundaries))]]
			}
			qs[i] = oracle.Query{IP: addrIn(rng, c.Prefix), T: int64(c.T)}
			continue
		}
		p := announced[rng.IntN(len(announced))]
		qs[i] = oracle.Query{IP: addrIn(rng, p), T: base + rng.Int64N(end-base)}
	}
	return qs, nil
}

// addrIn returns a uniformly random address of p, which must be masked.
func addrIn(rng *rand.Rand, p netip.Prefix) netip.Addr {
	b := p.Addr().AsSlice()
	for i := range b {
		// Free bits of byte i: all, some or none.
		free := min(max((i+1)*8-p.Bits(), 0), 8)
		b[i] |= byte(rng.Uint32()) & byte(1<<free-1) //nolint:gosec // low byte wanted
	}
	a, _ := netip.AddrFromSlice(b)
	return a
}
