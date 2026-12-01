package index_test

import (
	"context"
	"net/netip"
	"path/filepath"
	"slices"
	"testing"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/querygen"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

func same(r index.Result, a oracle.Answer, sets [][]uint32) bool {
	return r.Found == a.Found && r.Prefix == a.Prefix && r.Since == a.Since && r.Until == a.End &&
		slices.Equal(r.Origins, sets[a.Set])
}

func TestProp_IndexMatchesOracle(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		c := indextest.Cases().Draw(rt, "case")
		qs := indextest.Queries(c).Draw(rt, "queries")
		workers := rapid.IntRange(1, 4).Draw(rt, "workers")

		ix, err := index.Build(c.Base, c.End, c.Changes, c.Sets)
		if err != nil {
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

// fixtureChanges reduces the committed RouteViews fixtures, with the table
// dump taken at base. (It really is from 12:00, an hour after the updates.)
func fixtureChanges(t *testing.T, base uint32) ([]reduce.Change, [][]uint32) {
	t.Helper()
	ctx := context.Background()
	read := func(name string, f func(path string) error) {
		t.Helper()
		if err := f(filepath.Join("..", "mrt", "testdata", name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	var updates []mrt.Update
	read("updates-head.mrt", func(path string) error {
		rc, err := mrt.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		_, err = mrt.ReadUpdates(ctx, rc, func(u mrt.Update) error { updates = append(updates, u); return nil }, nil)
		return err
	})
	var entries []mrt.RIBEntry
	read("rib-head.mrt", func(path string) error {
		rc, err := mrt.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		_, err = mrt.ReadRIB(ctx, rc, func(e mrt.RIBEntry) error { entries = append(entries, e); return nil })
		return err
	})

	// The peers in order of appearance, those with updates first.
	var peers []mrt.PeerKey
	add := func(p mrt.PeerKey) {
		if len(peers) < reduce.MaxPeers && !slices.Contains(peers, p) {
			peers = append(peers, p)
		}
	}
	for _, u := range updates {
		add(u.Peer)
	}
	for _, e := range entries {
		add(e.Peer)
	}

	in := reduce.NewInterner()
	var changes []reduce.Change
	red, err := reduce.New(peers, in, func(c reduce.Change) { changes = append(changes, c) })
	if err != nil {
		t.Fatal(err)
	}
	err = red.InitFromRIB(base, func(yield func(mrt.RIBEntry) error) error {
		for _, e := range entries {
			if err := yield(e); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range updates {
		red.ApplyUpdate(u)
	}
	red.Flush()
	sets := make([][]uint32, in.Len())
	for i := range sets {
		sets[i] = in.Set(uint32(i)) //nolint:gosec // small
	}
	return changes, sets
}

// The CI oracle check on real data: no network and no data/raw needed.
func TestOracle_RealFixture(t *testing.T) {
	// Every record of updates-head.mrt is stamped 11:00:00, so the window is
	// the minute before and the minute after that second.
	const updatesAt = 1524567600 // 2018-04-24 11:00:00 UTC
	const base, end = updatesAt - 60, updatesAt + 60
	changes, sets := fixtureChanges(t, base)

	ix, err := index.Build(base, end, changes, sets)
	if err != nil {
		t.Fatal(err)
	}
	iv := oracle.FromChanges(end, changes)
	qs, err := querygen.Differential(1, base, end, changes, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	// The generated queries are inside announced prefixes; change some to the
	// second before, and some to random addresses.
	for i := range qs {
		switch i % 100 {
		case 10: // a boundary
			qs[i].T = max(qs[i].T-1, base)
		case 11:
			qs[i].IP = netip.AddrFrom4([4]byte{byte(i >> 8), byte(i), 1, 1}) //nolint:gosec // any address will do
		}
	}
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
	if byUpdate == 0 || byUpdate == len(qs) || fallback == 0 {
		t.Error("the queries do not reach updates, the table dump and fallbacks")
	}
}
