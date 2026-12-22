package main

import (
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/bench"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/querygen"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// smallInput is a two-day input of random changes with a B3 snapshot a day.
func smallInput() *bench.Input {
	const base = 1_700_006_400         // a UTC midnight
	rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // seeded test data
	in := &bench.Input{Days: 2, From: "2023-11-15", Collector: "test", Peers: 1, Base: base, End: base + 2*86400, Sets: [][]uint32{{}}}
	pfx := func(i int) netip.Prefix { return netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 0, byte(i), 0}), 24) } //nolint:gosec // small
	for s := range 40 {
		in.Sets = append(in.Sets, []uint32{uint32(64500 + s)}) //nolint:gosec // small
	}
	for i := range 2_000 {
		// Set ids grow with time, as the interner gives them out.
		in.Changes = append(in.Changes, reduce.Change{T: uint32(base + i*86), Prefix: pfx(rng.IntN(100)), //nolint:gosec // small
			Set: uint32(rng.IntN(1 + min(i/50+1, 40))), PeersSeen: 1}) //nolint:gosec // small
	}
	for d := range 2 {
		in.Daily = append(in.Daily, bench.Snapshot{At: base + int64(d)*86400 + 43200, Prefixes: []netip.Prefix{pfx(1), pfx(2)}, Sets: []uint32{40, 3}})
	}
	return in
}

func prepare(t *testing.T) (dir string, in *bench.Input) {
	t.Helper()
	dir, in = t.TempDir(), smallInput()
	ix, err := index.Build(in.Base, in.End, in.Changes, in.Sets, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := bench.Save(bench.InputPath(dir, in.Days), in); err != nil {
		t.Fatal(err)
	}
	if err := querygen.Save(bench.QueryPath(dir, bench.MixHeadline, in.Days), querygen.Generate(ix, bench.Seed, 20_000), bench.Seed); err != nil {
		t.Fatal(err)
	}
	return dir, in
}

func TestFullTable(t *testing.T) {
	in := smallInput()
	ix, err := index.Build(in.Base, in.End, in.Changes, in.Sets, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []uint32{0, 1, 86, 43_200, 86_400, 2*86_400 - 1} {
		want, wantN := tableByScan(ix, rel)
		got := make([]uint32, len(ix.Prefixes))
		if n := tableAt(ix, rel, got); n != wantN || !slices.Equal(got, want) {
			t.Errorf("at %d: %d announced, want %d", rel, n, wantN)
		}
		// No prefix covers another here, so each one's own lookup agrees.
		for id := range got {
			r, err := ix.Lookup(ix.Prefix(uint32(id)).Addr(), ix.Base+int64(rel)) //nolint:gosec // small
			if err != nil || r.Found != (got[id] != 0) || (r.Found && !slices.Equal(r.Origins, in.Sets[got[id]])) {
				t.Fatalf("at %d: prefix %v: table has set %d, Lookup %+v, %v", rel, ix.Prefix(uint32(id)), got[id], r, err) //nolint:gosec // small
			}
		}
	}
}

func TestFullTableAndGCStudyCommands(t *testing.T) {
	dir, _ := prepare(t)
	out := t.TempDir()
	log := slog.New(slog.DiscardHandler)
	if err := run(t.Context(), []string{"fulltable", "-dir", dir, "-size", "2d", "-out", out}, io.Discard, log); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"gcstudy", "-dir", dir, "-size", "2d", "-dur", "1s", "-rate", "100000", "-out", out}, io.Discard, log); err != nil {
		t.Fatal(err)
	}
	for glob, want := range map[string][]string{
		"raw/bench/*-fulltable-local.txt": {"whole table at the window midpoint 2023-11-16T00:00:00Z: median", " · power="},
		"raw/gc/*-local.txt":              {"b0p/rr", "runtime.GC() p90, ms", "GC share of CPU", "(3) b0p: per second", " · power="},
	} {
		m, _ := filepath.Glob(filepath.Join(out, glob))
		if len(m) != 1 {
			t.Fatalf("%s: %v", glob, m)
		}
		b, err := os.ReadFile(m[0])
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range want {
			if !strings.Contains(string(b), w) {
				t.Errorf("%s lacks %q:\n%s", glob, w, b)
			}
		}
	}
	if err := run(t.Context(), []string{"gcstudy", "-dir", dir, "-size", "2d", "-struct", "nope"}, io.Discard, log); err == nil {
		t.Error("unknown structure accepted")
	}
}

func TestPauseQuantile(t *testing.T) {
	edges := []float64{0, 1, 2, 4, math.Inf(1)}
	a := &gcSample{pauses: []uint64{5, 0, 0, 0}, edges: edges}
	b := &gcSample{pauses: []uint64{5, 98, 1, 1}, edges: edges}
	for q, want := range map[float64]float64{0.5: 2, 0.98: 2, 0.99: 4, 1: 4} {
		if got, n := pauseQuantile(a, b, q); got != want || n != 100 {
			t.Errorf("q=%g: %g of %d, want %g of 100", q, got, n, want)
		}
	}
	if got, n := pauseQuantile(a, a, 0.99); got != 0 || n != 0 {
		t.Errorf("no pauses: %g, %d", got, n)
	}
}

// Truncate gives what the reducer would have given for the shorter window.
func TestTruncate(t *testing.T) {
	in := smallInput()
	got, err := bench.Truncate(in, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got.Days != 1 || got.End != in.Base+86400 || len(got.Daily) != 1 {
		t.Fatalf("days %d, end %d, %d snapshots", got.Days, got.End, len(got.Daily))
	}
	top := uint32(0)
	for i, c := range got.Changes {
		if c != in.Changes[i] {
			t.Fatalf("change %d differs", i)
		}
		top = max(top, c.Set)
	}
	if n := len(got.Changes); int64(got.Changes[n-1].T) >= got.End || int64(in.Changes[n].T) < got.End {
		t.Errorf("cut at %d changes", n)
	}
	// The snapshot's set 40 comes after the day's stream, so it is the next id.
	if d := got.Daily[0]; d.Sets[0] != top+1 || d.Sets[1] != 3 || !slices.Equal(got.Sets[d.Sets[0]], in.Sets[40]) || len(got.Sets) != int(top)+2 {
		t.Errorf("snapshot sets %v of %d, stream's top is %d", d.Sets, len(got.Sets), top)
	}
	if in.Daily[0].Sets[0] != 40 || len(in.Sets) != 41 {
		t.Error("the source was modified")
	}
	if _, err := bench.Truncate(in, 3); err == nil {
		t.Error("cut 3 days from 2")
	}
}
