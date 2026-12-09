package bench

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/querygen"
)

// The harness on the committed real fixture: inputs round-trip, every exact
// structure answers as the index does, and B3 builds from saved snapshots.
func TestHarnessOnFixture(t *testing.T) {
	const base, end = indextest.FixtureUpdatesAt - 60, indextest.FixtureUpdatesAt + 60
	t.Chdir("../internal/index") // Fixture reads ../mrt/testdata
	changes, sets := indextest.Fixture(t, base)
	in := &Input{Days: 1, From: "2018-04-24", Collector: "route-views2", Peers: 1, Base: base, End: end, Changes: changes, Sets: sets}
	ix, err := index.Build(base, end, changes, sets, nil)
	if err != nil {
		t.Fatal(err)
	}
	// One snapshot: the state at base, as a dump at base would give it.
	var snap Snapshot
	snap.At = base
	for id := range uint32(len(ix.Prefixes)) { //nolint:gosec // small
		if r, err := ix.Lookup(ix.Prefix(id).Addr(), base); err == nil && r.Found && r.Prefix == ix.Prefix(id) {
			snap.Prefixes = append(snap.Prefixes, r.Prefix)
			snap.Sets = append(snap.Sets, ix.Ev[ix.Off[id]].Set)
		}
	}
	in.Daily = []Snapshot{snap}

	dir := t.TempDir()
	if err := Save(InputPath(dir, 1), in); err != nil {
		t.Fatal(err)
	}
	qs := querygen.Generate(ix, Seed, 5_000)
	if err := querygen.Save(QueryPath(dir, MixHeadline, 1), qs, Seed); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Changes, in.Changes) || len(got.Sets) != len(in.Sets) || len(got.Daily) != 1 || !slices.Equal(got.Daily[0].Prefixes, snap.Prefixes) {
		t.Fatal("input did not round-trip")
	}
	if _, err := Load(dir, 3); !errors.Is(err, ErrNoInput) || !strings.Contains(err.Error(), "size=3d") {
		t.Errorf("missing size: err = %v", err)
	}
	lq, seed, err := LoadQueries(dir, MixHeadline, 1)
	if err != nil || seed != Seed || len(lq) != len(qs) {
		t.Fatalf("queries: %d, seed %d, %v", len(lq), seed, err)
	}
	if _, _, err := LoadQueries(dir, MixMiss, 1); !errors.Is(err, ErrNoInput) {
		t.Errorf("missing miss mix: err = %v", err)
	}

	if e := Events(got); e != len(ix.Ev) {
		t.Errorf("Events = %d, index has %d", e, len(ix.Ev))
	}
	var want []Answer
	for _, s := range Structures() {
		b, err := s.Measure(got)
		if err != nil {
			t.Fatalf("%s: %v", s.Name, err)
		}
		if b.Bytes <= 0 {
			t.Errorf("%s: %d bytes", s.Name, b.Bytes)
		}
		switch {
		case s.Name == "rr":
			want = Record(b.Lookup, lq)
		case s.Exact:
			if n, first := Check(want, b.Lookup, lq); n > 0 {
				t.Errorf("%s: %d mismatches; first: %s", s.Name, n, first)
			}
		default: // B3 at base answers as the index does at base
			for _, q := range lq[:100] {
				p, o, f := b.Lookup(q.IP, base)
				r, _ := ix.Lookup(q.IP, base)
				if f != r.Found || p != r.Prefix || !slices.Equal(o, r.Origins) {
					t.Fatalf("%s %v: (%v %v %v), index %+v", s.Name, q.IP, p, o, f, r)
				}
			}
		}
	}
	if Structures()[0].Name != "rr" {
		t.Error("the index must come first: the others are checked against it")
	}
	if !strings.HasPrefix(Header(), "local · ") || !strings.Contains(Header(), " · GOMAXPROCS=") {
		t.Errorf("header %q", Header())
	}
}
