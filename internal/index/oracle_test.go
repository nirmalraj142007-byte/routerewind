package index_test

import (
	"context"
	"slices"
	"testing"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/querygen"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

func same(r index.Result, a oracle.Answer, sets [][]uint32) bool {
	return r.Found == a.Found && r.Prefix == a.Prefix && r.Since == a.Since && r.Until == a.End &&
		r.PeersSeen == a.PeersSeen && slices.Equal(r.Origins, sets[a.Set])
}

func TestProp_IndexMatchesOracle(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		c := indextest.Cases().Draw(rt, "case")
		qs := indextest.Queries(c).Draw(rt, "queries")
		workers := rapid.IntRange(1, 4).Draw(rt, "workers")

		ix, err := index.Build(c.Base, c.End, c.Changes, c.Sets, nil)
		if err != nil {
			rt.Fatal(err)
		}
		if err := ix.Validate(); err != nil {
			rt.Fatal(err)
		}
		iv := oracle.FromChanges(c.End, c.Changes)
		batch, err := oracle.LookupBatch(context.Background(), iv, qs, workers)
		if err != nil {
			rt.Fatal(err)
		}
		for i, q := range qs {
			want := oracle.Lookup(iv, q)
			if batch[i] != want {
				rt.Errorf("%v: LookupBatch %+v, oracle Lookup %+v", q, batch[i], want)
			}
			got, err := ix.Lookup(q.IP, q.T)
			if err != nil {
				rt.Fatalf("%v: %v", q, err)
			}
			if !same(got, want, c.Sets) {
				rt.Errorf("%v: index %+v, oracle %+v", q, got, want)
			}
		}
	})
}

// The CI oracle check on real data: no network and no data/raw needed.
func TestOracle_RealFixture(t *testing.T) {
	// Every record of updates-head.mrt is stamped 11:00:00, so the window is
	// the minute before and the minute after that second.
	const base, end = indextest.FixtureUpdatesAt - 60, indextest.FixtureUpdatesAt + 60
	changes, sets := indextest.Fixture(t, base)

	ix, err := index.Build(base, end, changes, sets, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ix.Validate(); err != nil {
		t.Fatal(err)
	}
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
	// Coverage: answers decided by an update, and answers where a longer known
	// prefix covers the address but is not announced at that time.
	mismatches, byUpdate, fallback := 0, 0, 0
	for i, q := range qs {
		got, err := ix.Lookup(q.IP, q.T)
		if err != nil {
			t.Fatalf("%v: %v", q, err)
		}
		if answers[i].Since > base {
			byUpdate++
		}
		if slices.ContainsFunc(changes, func(c reduce.Change) bool {
			return c.Prefix.Contains(q.IP) && c.Prefix.Bits() > got.Prefix.Bits()
		}) {
			fallback++
		}
		if got.Found && (got.PeersSeen < 1 || int(got.PeersSeen) > reduce.MaxPeers) {
			t.Errorf("%v: a hit seen by %d peers", q, got.PeersSeen)
		}
		if !same(got, answers[i], sets) {
			if mismatches++; mismatches <= 10 {
				t.Errorf("%v: index %+v, oracle %+v", q, got, answers[i])
			}
		}
	}
	t.Logf("window [%d, %d), %d changes, %d events, %d prefixes, %d queries: %d decided by an update, %d by a prefix other than the longest known, %d mismatches",
		base, end, len(changes), len(ix.Ev), len(ix.Prefixes), len(qs), byUpdate, fallback, mismatches)
	if mismatches > 0 {
		t.Errorf("%d mismatches", mismatches)
	}
	// The forest on real prefixes: d, the prefixes a Lookup walks at most.
	if err := ix.CheckForest(); err != nil {
		t.Error(err)
	}
	v4, v6 := ix.Depth()
	t.Logf("forest: max depth %d (IPv4), %d (IPv6)", v4, v6)
	if v4 < 1 || v4 > 32 || v6 > 129 {
		t.Errorf("max depth %d (IPv4), %d (IPv6): want 1..32 and at most 129", v4, v6)
	}
	if byUpdate == 0 || byUpdate == len(qs) || fallback == 0 {
		t.Error("the queries do not reach updates, the table dump and fallbacks")
	}
}
