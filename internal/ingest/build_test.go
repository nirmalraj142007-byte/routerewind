package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/manifest"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/segment"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

const testEnv = "test"

type tb interface {
	Helper()
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

func testConfig(peers []mrt.PeerKey, windowDays int, clock time.Time) Config {
	return Config{
		Env: testEnv, Collector: "route-views2", Peers: peers, WindowDays: windowDays,
		CodeVersion: strings.Repeat("ab", 20),
		UpdateEvery: updEvery,
		Now:         func() time.Time { return clock },
		Log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func newStore(t *testing.T) *store.Dir {
	t.Helper()
	st, err := store.NewDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func day(n int) time.Time { return synthDay0.Add(time.Duration(n) * 24 * time.Hour) }

// published is a store's current generation: the manifest, the objects'
// bytes and the index loaded from the segment.
type published struct {
	m          manifest.Manifest
	seg, state []byte
	ix         *index.Index
}

func current(t tb, st store.Store) published {
	t.Helper()
	ctx := context.Background()
	m, g, err := manifest.Read(ctx, st, manifest.Name(testEnv))
	if err != nil || g == 0 {
		t.Fatalf("manifest: generation %d, %v", g, err)
	}
	p := published{m: m}
	if p.seg, _, err = st.Read(ctx, m.Current.Segment); err != nil {
		t.Fatal(err)
	}
	if p.state, _, err = st.Read(ctx, m.Current.State); err != nil {
		t.Fatal(err)
	}
	if p.ix, _, err = segment.Load(ctx, bytes.NewReader(p.seg), int64(len(p.seg))); err != nil {
		t.Fatal(err)
	}
	return p
}

// sameAsFull checks that inc (built incrementally) and full (one Full run)
// published the same generation content: the same index, and byte for byte
// the same segment and state objects once full's are written under inc's
// generation number (the only field that differs by construction). It returns
// the SHA-256 of inc's segment and state objects and of full's re-written ones.
func sameAsFull(t tb, inc, full published) (incSeg, incState, fullSeg, fullState string) {
	t.Helper()
	if a, b := inc.ix.SHA256(), full.ix.SHA256(); a != b {
		t.Fatalf("index sha256: incremental %x, full %x\nincremental base %d end %d P %d E %d\nfull        base %d end %d P %d E %d",
			a, b, inc.ix.Base, inc.ix.End, len(inc.ix.Prefixes), len(inc.ix.Ev), full.ix.Base, full.ix.End, len(full.ix.Prefixes), len(full.ix.Ev))
	}
	gen := inc.m.Current.Gen
	var seg bytes.Buffer
	var code [20]byte
	copy(code[:], inc.seg[segmentCodeOffset:])
	if _, _, err := segment.Write(&seg, full.ix, segment.Meta{Gen: gen, CodeVersion: code}); err != nil {
		t.Fatal(err)
	}
	fs, err := segment.LoadState(context.Background(), bytes.NewReader(full.state), int64(len(full.state)))
	if err != nil {
		t.Fatal(err)
	}
	var stb bytes.Buffer
	if _, _, err := segment.WriteState(&stb, fs, gen); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(seg.Bytes(), inc.seg) {
		t.Fatalf("segment objects differ: incremental %d bytes, full %d bytes", len(inc.seg), seg.Len())
	}
	if !bytes.Equal(stb.Bytes(), inc.state) {
		t.Fatalf("state objects differ: incremental %d bytes, full %d bytes", len(inc.state), stb.Len())
	}
	if inc.m.InputCursor != full.m.InputCursor {
		t.Fatalf("cursor: incremental %+v, full %+v", inc.m.InputCursor, full.m.InputCursor)
	}
	h := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	return h(inc.seg), h(inc.state), h(seg.Bytes()), h(stb.Bytes())
}

// segmentCodeOffset is where the code version sits in a segment header:
// magic 4, version 2, gen 8, base 8, end 8, p 4, e 4, sets 4, asns 4, gaps 4.
const segmentCodeOffset = 50

// TestProp_IncrementalEqualsFull is R10's CI test: Full over days 1..j, then one
// Incremental per day up to k+1, publishes the same index, segment bytes and
// state bytes as one Full over days 1..k+1 with the same cutoff. The window is
// 1 or 2 days, so the retention cut is exercised.
func TestProp_IncrementalEqualsFull(t *testing.T) {
	if f := flag.Lookup("rapid.checks"); f != nil && f.Value.String() == f.DefValue {
		if err := f.Value.Set("200"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Value.Set(f.DefValue) })
	}
	ctx := t.Context()
	clock := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	var last string // the last case's SHA-256 pairs, for the log
	rapid.Check(t, func(rt *rapid.T) {
		k := rapid.IntRange(1, 3).Draw(rt, "k")
		j := rapid.IntRange(1, k).Draw(rt, "full days")
		cfg := testConfig(synthPeers, rapid.IntRange(1, 2).Draw(rt, "window days"), clock)
		src := synthSource(rt, k+1)
		dropped, damaged := damageUpdates(rt, src)

		inc := newStore(t)
		if _, err := Full(ctx, cfg, src, inc, day(0), day(j)); err != nil {
			rt.Fatal(err)
		}
		for d := j + 1; d <= k+1; d++ {
			res, err := Incremental(ctx, cfg, src, inc, day(d))
			if err != nil || res.LostRace {
				rt.Fatalf("incremental to day %d: %+v, %v", d, res, err)
			}
		}
		full := newStore(t)
		if _, err := Full(ctx, cfg, src, full, day(0), day(k+1)); err != nil {
			rt.Fatal(err)
		}
		pi, pf := current(rt, inc), current(rt, full)
		is, ist, fs, fst := sameAsFull(rt, pi, pf)
		last = fmt.Sprintf("k=%d j=%d decoders=GOMAXPROCS\nsegment sha256  incremental %s  full %s\nstate sha256    incremental %s  full %s", k, j, is, fs, ist, fst)
		checkGaps(rt, pf.ix, src, dropped, damaged)
		if want := uint64(1 + k + 1 - j); pi.m.Current.Gen != want { //nolint:gosec // small, positive
			rt.Fatalf("generation %d, want %d", pi.m.Current.Gen, want)
		}
		// Generations older than N-2 are gone; N, N-1, N-2 are there.
		for _, dir := range []string{"segments/", "state/"} {
			names, err := inc.List(ctx, dir)
			if err != nil {
				rt.Fatal(err)
			}
			if want := min(int(pi.m.Current.Gen), 1+manifest.MaxPrevious); len(names) != want { //nolint:gosec // small
				rt.Fatalf("%s: %d objects %v, want %d", dir, len(names), names, want)
			}
		}
	})
	t.Logf("last case: %s", last)
}

// TestIncrementalDeterministic: Incremental from the same starting state into
// two stores writes byte-identical objects, manifest included (its clock is
// fixed); and a rerun after a crash that left the new objects behind, before
// the commit, publishes the same generation.
func TestIncrementalDeterministic(t *testing.T) {
	ctx := t.Context()
	clock := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	rapid.Check(t, func(rt *rapid.T) {
		cfg := testConfig(synthPeers, 2, clock)
		src := synthSource(rt, 3)
		var stores []*store.Dir
		for range 3 {
			st := newStore(t)
			if _, err := Full(ctx, cfg, src, st, day(0), day(1)); err != nil {
				rt.Fatal(err)
			}
			stores = append(stores, st)
		}
		// The third store crashed after writing generation 2's objects.
		want := snapshot(rt, stores[0])
		res, err := Incremental(ctx, cfg, src, stores[0], day(2))
		if err != nil {
			rt.Fatal(err)
		}
		if res.Files != 4+2 { // day 2: four update files, two dumps
			rt.Fatalf("applied %d files, want 6", res.Files)
		}
		if _, err := Incremental(ctx, cfg, src, stores[1], day(2)); err != nil {
			rt.Fatal(err)
		}
		a, b := snapshot(rt, stores[0]), snapshot(rt, stores[1])
		if !maps(a, b) {
			rt.Fatalf("objects differ:\n%v\n%v", keys(a), keys(b))
		}
		if maps(a, want) {
			rt.Fatal("incremental changed nothing")
		}
		for _, name := range []string{res.Segment, res.State} {
			if _, err := stores[2].Create(ctx, name, bytes.NewReader(a[name])); err != nil {
				rt.Fatal(err)
			}
		}
		if _, err := Incremental(ctx, cfg, src, stores[2], day(2)); err != nil {
			rt.Fatalf("rerun after a crash: %v", err)
		}
		if c := snapshot(rt, stores[2]); !maps(a, c) {
			rt.Fatalf("rerun objects differ:\n%v\n%v", keys(a), keys(c))
		}
	})
}

// TestIncrementalLostRace: two runs from the same manifest, one commits, the
// other reports LostRace with no error; the store holds the winner's
// generation.
func TestIncrementalLostRace(t *testing.T) {
	ctx := t.Context()
	rapid.Check(t, func(rt *rapid.T) {
		src := synthSource(rt, 2)
		st := newStore(t)
		base := testConfig(synthPeers, 28, time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC))
		if _, err := Full(ctx, base, src, st, day(0), day(1)); err != nil {
			rt.Fatal(err)
		}
		results := make([]Result, 2)
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i := range results {
			cfg := base
			clock := base.now().Add(time.Duration(i+1) * time.Minute) // manifests differ
			cfg.Now = func() time.Time { return clock }
			wg.Go(func() { results[i], errs[i] = Incremental(ctx, cfg, src, st, day(2)) })
		}
		wg.Wait()
		lost := 0
		for i := range results {
			if errs[i] != nil {
				rt.Fatal(errs[i])
			}
			if results[i].LostRace {
				lost++
			}
		}
		if lost != 1 {
			rt.Fatalf("%d runs lost the race, want 1: %+v", lost, results)
		}
		if p := current(rt, st); p.m.Current.Gen != 2 || len(p.m.Previous) != 1 {
			rt.Fatalf("manifest after the race: %+v", p.m)
		}
	})
}

func TestFullRefusesExistingManifest(t *testing.T) {
	ctx := t.Context()
	rapid.Check(t, func(rt *rapid.T) {
		src := synthSource(rt, 1)
		st := newStore(t)
		// Two Full runs on an empty store: the commit settles it.
		results := make([]Result, 2)
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i := range results {
			clock := time.Date(2026, 12, 8, i, 0, 0, 0, time.UTC) // manifests differ
			cfg := testConfig(synthPeers, 28, clock)
			wg.Go(func() { results[i], errs[i] = Full(ctx, cfg, src, st, day(0), day(1)) })
		}
		wg.Wait()
		// One may also see the other's manifest before starting.
		won, lost := 0, 0
		for i := range results {
			switch {
			case errs[i] == nil && !results[i].LostRace:
				won++
			case errs[i] == nil || errors.Is(errs[i], ErrManifestExists):
				lost++
			default:
				rt.Fatal(errs[i])
			}
		}
		if won != 1 || lost != 1 {
			rt.Fatalf("%d won, %d lost: %+v %v", won, lost, results, errs)
		}
		// A later Full refuses before doing any work.
		cfg := testConfig(synthPeers, 28, time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC))
		if _, err := Full(ctx, cfg, src, st, day(0), day(1)); !errors.Is(err, ErrManifestExists) {
			rt.Fatalf("full on an initialised store: %v", err)
		}
	})
}

func TestIncrementalRejectsCorruptState(t *testing.T) {
	ctx := t.Context()
	rapid.Check(t, func(rt *rapid.T) {
		src := synthSource(rt, 2)
		root := t.TempDir()
		st, err := store.NewDir(root)
		if err != nil {
			rt.Fatal(err)
		}
		cfg := testConfig(synthPeers, 28, time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC))
		res, err := Full(ctx, cfg, src, st, day(0), day(1))
		if err != nil {
			rt.Fatal(err)
		}
		b, _, err := st.Read(ctx, res.State)
		if err != nil {
			rt.Fatal(err)
		}
		b[len(b)-1] ^= 1
		if err := st.Delete(ctx, res.State); err != nil {
			rt.Fatal(err)
		}
		if _, err := st.Create(ctx, res.State, bytes.NewReader(b)); err != nil {
			rt.Fatal(err)
		}
		if _, err := Incremental(ctx, cfg, src, st, day(2)); err == nil || !strings.Contains(err.Error(), "crc32c") {
			rt.Fatalf("corrupt state: %v", err)
		}
	})
}

func snapshot(t tb, st store.Store) map[string][]byte {
	t.Helper()
	ctx := context.Background()
	names, err := st.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string][]byte, len(names))
	for _, n := range names {
		b, _, err := st.Read(ctx, n)
		if err != nil {
			t.Fatal(err)
		}
		out[n] = b
	}
	return out
}

func maps(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || !bytes.Equal(v, w) {
			return false
		}
	}
	return true
}

func keys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// damageUpdates removes some update files from src (missing files, a
// collector outage) and cuts the last bytes off others (records that fail to
// decode). It returns the starts of each kind.
func damageUpdates(rt *rapid.T, src *memSource) (dropped, damaged []time.Time) {
	var keep []FileRef
	for _, f := range src.files {
		if f.Kind != KindUpdates {
			keep = append(keep, f)
			continue
		}
		switch rapid.IntRange(0, 9).Draw(rt, "damage") {
		case 0:
			dropped = append(dropped, f.Start)
			continue
		case 1:
			if b := src.data[f.Name]; len(b) > 0 {
				src.data[f.Name] = b[:len(b)-1]
				damaged = append(damaged, f.Start)
			}
		}
		keep = append(keep, f)
	}
	src.files = keep
	return dropped, damaged
}

// checkGaps checks ix's gaps against the damage done: every second of a
// dropped or damaged file's span inside the window is in a gap, and every
// second of an intact file's span is not.
func checkGaps(rt *rapid.T, ix *index.Index, src *memSource, dropped, damaged []time.Time) {
	ip := synthPrefixes[0].Addr()
	probe := func(start time.Time, want bool) {
		for _, at := range []int64{start.Unix(), start.Add(updEvery / 2).Unix(), start.Add(updEvery).Unix() - 1} {
			if at < ix.Base || at >= ix.End {
				continue
			}
			r, err := ix.Lookup(ip, at)
			if err != nil {
				rt.Fatal(err)
			}
			if r.Gap != want {
				rt.Fatalf("at %s: gap %v, want %v (gaps %v from %d)", time.Unix(at, 0).UTC(), r.Gap, want, ix.Gaps, ix.Base)
			}
		}
	}
	for _, t := range append(slices.Clone(dropped), damaged...) {
		probe(t, true)
	}
	for _, f := range src.files {
		if f.Kind == KindUpdates && !slices.ContainsFunc(damaged, f.Start.Equal) {
			probe(f.Start, false)
		}
	}
}
