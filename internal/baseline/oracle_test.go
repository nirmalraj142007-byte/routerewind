package baseline

import (
	"context"
	"fmt"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/querygen"
)

// The baselines against the oracle on real data, with the same window and
// queries as the index's TestOracle_RealFixture.
func TestOracle_RealFixture(t *testing.T) {
	const base, end = indextest.FixtureUpdatesAt - 60, indextest.FixtureUpdatesAt + 60
	changes, sets := indextest.Fixture(t, base)

	iv := oracle.FromChanges(end, changes)
	qs, err := querygen.Differential(1, base, end, changes, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	indextest.MixFixtureQueries(qs, base)
	answers, err := oracle.LookupBatch(context.Background(), iv, qs, 4)
	if err != nil {
		t.Fatal(err)
	}

	check := func(t *testing.T, lookup func(q oracle.Query) (oracle.Answer, error)) {
		t.Helper()
		mismatches := 0
		for i, q := range qs {
			got, err := lookup(q)
			if err != nil {
				t.Fatalf("%v: %v", q, err)
			}
			if got != noPeers(answers[i]) {
				if mismatches++; mismatches <= 10 {
					t.Errorf("%v: got %+v, oracle %+v", q, got, answers[i])
				}
			}
		}
		t.Logf("%d changes, %d queries: %d mismatches", len(changes), len(qs), mismatches)
		if mismatches > 0 {
			t.Errorf("%d mismatches", mismatches)
		}
	}

	t.Run("B0'", func(t *testing.T) {
		ms := NewMapSlices(base, end, changes, sets)
		check(t, func(q oracle.Query) (oracle.Answer, error) { return ms.Lookup(q.IP, q.T) })
	})
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			s := v.build(base, end, changes, sets)
			check(t, func(q oracle.Query) (oracle.Answer, error) { return s.Lookup(q.IP, q.T) })
		})
	}
	t.Run("B2", func(t *testing.T) {
		pe, err := NewPerEvent(base, end, changes, sets, 1<<40)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%d events, %d versions", len(pe.ev), pe.Versions())
		check(t, func(q oracle.Query) (oracle.Answer, error) { return pe.Lookup(q.IP, q.T) })
	})
	// The fixture has fewer events than 1k, so those leave one checkpoint and
	// replay from base; k = 64 also selects checkpoints on real data.
	for _, k := range []int{64, 1_000, 10_000} {
		t.Run(fmt.Sprintf("B2b/k=%d", k), func(t *testing.T) {
			cp := NewCheckpoint(base, end, changes, sets, k)
			checkPoints(t, cp)
			t.Logf("%d events, %d checkpoints", len(cp.ev), len(cp.points))
			check(t, func(q oracle.Query) (oracle.Answer, error) { return cp.Lookup(q.IP, q.T) })
		})
	}
}
