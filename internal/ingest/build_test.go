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
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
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
	testutil.NoLeaks(t)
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
	testutil.NoLeaks(t)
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
// other reports LostRace with no error (or, if it read the manifest only
// after the winner's commit, ErrUpToDate: nothing new); either way it
// publishes nothing and the store holds the winner's generation.
func TestIncrementalLostRace(t *testing.T) {
	testutil.NoLeaks(t)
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
			switch {
			case errors.Is(errs[i], ErrUpToDate):
				lost++ // started after the other's commit
			case errs[i] != nil:
				rt.Fatal(errs[i])
			case results[i].LostRace:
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

// TestIncrementalLostRaceForced is TestIncrementalLostRace with the one
// interleaving that once let both runs win: run b has read the manifest's
// content but not yet its number when run a runs from start to commit. Run b
// must not get a's number with the content from before it.
func TestIncrementalLostRaceForced(t *testing.T) {
	testutil.NoLeaks(t)
	ctx := t.Context()
	rapid.Check(t, func(rt *rapid.T) {
		src := synthSource(rt, 2)
		st := newStore(t)
		base := testConfig(synthPeers, 28, time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC))
		if _, err := Full(ctx, base, src, st, day(0), day(1)); err != nil {
			rt.Fatal(err)
		}
		run := func(i int) (Result, error) {
			cfg := base
			clock := base.now().Add(time.Duration(i) * time.Minute) // manifests differ
			cfg.Now = func() time.Time { return clock }
			return Incremental(ctx, cfg, src, st, day(2))
		}
		var a Result
		var aErr error
		ran := false
		st.Between = func(op, name string) {
			if op == "read" && name == manifest.Name(testEnv) && !ran {
				ran = true
				a, aErr = run(1)
			}
		}
		b, bErr := run(2)
		if !ran || aErr != nil || a.LostRace || a.Gen != 2 {
			rt.Fatalf("run a: ran %v, %+v, %v", ran, a, aErr)
		}
		if !errors.Is(bErr, ErrUpToDate) && (bErr != nil || !b.LostRace) {
			rt.Fatalf("both runs published generation 2:\na %+v\nb %+v, %v", a, b, bErr)
		}
		p := current(rt, st)
		if p.m.Current.Gen != 2 || len(p.m.Previous) != 1 || !p.m.UpdatedAt.Equal(base.now().Add(time.Minute)) {
			rt.Fatalf("the manifest is not run a's: %+v", p.m)
		}
	})
}

// TestFullReplacesLineage: two Full runs on an empty store are settled by the
// commit; a later Full (a backfill) commits the next generation at the
// manifest's object generation, keeps the old ones as previous, and the next
// Incremental continues from the backfill.
func TestFullReplacesLineage(t *testing.T) {
	testutil.NoLeaks(t)
	ctx := t.Context()
	rapid.Check(t, func(rt *rapid.T) {
		src := synthSource(rt, 2)
		st := newStore(t)
		results := make([]Result, 2)
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i := range results {
			clock := time.Date(2026, 12, 8, i, 0, 0, 0, time.UTC) // manifests differ
			cfg := testConfig(synthPeers, 28, clock)
			wg.Go(func() { results[i], errs[i] = Full(ctx, cfg, src, st, day(0), day(1)) })
		}
		wg.Wait()
		// Both read the empty store and one lost, or one started after the
		// other's commit and published the next generation.
		won := 0
		for i := range results {
			if errs[i] != nil {
				rt.Fatal(errs[i])
			}
			if !results[i].LostRace {
				won++
			}
		}
		p := current(rt, st)
		if won == 0 || p.m.Current.Gen != uint64(won) { //nolint:gosec // 1 or 2
			rt.Fatalf("%d won, manifest at gen %d: %+v", won, p.m.Current.Gen, results)
		}

		// A backfill over the same days: the next generation, same window.
		cfg := testConfig(synthPeers, 28, time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC))
		before := p.m
		res, err := Full(ctx, cfg, src, st, day(0), day(1))
		if err != nil || res.LostRace {
			rt.Fatalf("backfill: %+v, %v", res, err)
		}
		p = current(rt, st)
		if res.Gen != before.Current.Gen+1 || p.m.Current.Gen != res.Gen || p.m.Previous[0] != before.Current {
			rt.Fatalf("backfill gen %d, manifest %+v, before %+v", res.Gen, p.m, before)
		}
		if !res.UpTo.Equal(day(1)) {
			rt.Fatalf("backfill window ends %v", res.UpTo)
		}
		inc, err := Incremental(ctx, cfg, src, st, day(2))
		if err != nil || inc.Gen != res.Gen+1 {
			rt.Fatalf("incremental after the backfill: %+v, %v", inc, err)
		}
		// Retried with the same -upto: nothing new, nothing published.
		if again, err := Incremental(ctx, cfg, src, st, day(2)); !errors.Is(err, ErrUpToDate) {
			rt.Fatalf("rerun: %+v, %v", again, err)
		}
		if g := current(rt, st).m.Current.Gen; g != inc.Gen {
			rt.Fatalf("rerun published gen %d", g)
		}
	})
}

func TestIncrementalRejectsCorruptState(t *testing.T) {
	testutil.NoLeaks(t)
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

// TestCatchUpAndGarbage: with MaxSpan a run far behind advances the window by
// at most MaxSpan; after each commit the objects of generations older than
// N-2 and orphans at or below N are deleted, while later generations' objects
// and names that are not generations stay.
func TestCatchUpAndGarbage(t *testing.T) {
	testutil.NoLeaks(t)
	ctx := t.Context()
	rapid.Check(t, func(rt *rapid.T) {
		src := synthSource(rt, 3)
		st := newStore(t)
		cfg := testConfig(synthPeers, 28, time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC))
		first, err := Full(ctx, cfg, src, st, day(0), day(1))
		if err != nil {
			rt.Fatal(err)
		}
		orphan := manifest.SegmentName(testEnv, 2, [32]byte{0xde, 0xad})
		later := manifest.SegmentName(testEnv, 9, [32]byte{0xbe, 0xef})
		sample := "segments/" + testEnv + "/sample.rrwd"
		for _, name := range []string{orphan, later, sample} {
			if _, err := st.Create(ctx, name, strings.NewReader("x")); err != nil {
				rt.Fatal(err)
			}
		}

		cfg.MaxSpan = 12 * time.Hour
		var deleted []string
		for i, want := range []time.Time{day(1).Add(12 * time.Hour), day(2), day(2).Add(12 * time.Hour)} {
			res, err := Incremental(ctx, cfg, src, st, day(3))
			if err != nil || res.LostRace {
				rt.Fatalf("run %d: %+v, %v", i, res, err)
			}
			if !res.UpTo.Equal(want) || res.Gen != uint64(i+2) { //nolint:gosec // small
				rt.Fatalf("run %d: gen %d up to %v, want %v", i, res.Gen, res.UpTo, want)
			}
			deleted = append(deleted, res.Deleted...)
			// The manifest's current and previous objects all survive the
			// collection, and the current generation still loads.
			p := current(rt, st)
			for _, ref := range append([]manifest.GenRef{p.m.Current}, p.m.Previous...) {
				for _, name := range []string{ref.Segment, ref.State} {
					if slices.Contains(res.Deleted, name) {
						rt.Fatalf("run %d deleted %s, named by the manifest", i, name)
					}
					if _, err := st.Attrs(ctx, name); err != nil {
						rt.Fatalf("run %d: %s named by the manifest: %v", i, name, err)
					}
				}
			}
			if p.ix.Gen != res.Gen {
				rt.Fatalf("run %d: current segment holds gen %d", i, p.ix.Gen)
			}
			if p.m.CodeVersion != cfg.CodeVersion || cfg.CodeVersion == "" {
				rt.Fatalf("run %d: manifest code_version %q, want %q", i, p.m.CodeVersion, cfg.CodeVersion)
			}
		}
		slices.Sort(deleted)
		want := []string{first.Segment, orphan, first.State}
		slices.Sort(want)
		if !slices.Equal(deleted, want) {
			rt.Fatalf("deleted %v, want %v", deleted, want)
		}
		for _, name := range []string{later, sample} {
			if _, err := st.Attrs(ctx, name); err != nil {
				rt.Fatalf("%s: %v", name, err)
			}
		}
	})
}

func TestObjectGen(t *testing.T) {
	testutil.NoLeaks(t)
	for name, want := range map[string]uint64{
		manifest.SegmentName("prod", 12, [32]byte{1}): 12,
		manifest.StateName("prod", 3, [32]byte{1}):    3,
		"segments/prod/sample.rrwd":                   0,
		"segments/prod/gen-1-abc.rrwd":                0,
		"segments/prod/gen-00000000-abc.rrwd":         0,
	} {
		if g, ok := objectGen(name); g != want || ok != (want != 0) {
			t.Errorf("objectGen(%q) = %d, %v", name, g, ok)
		}
	}
}

// TestCatchUp: a store two days behind catches up in 6-hour windows, each
// its own generation, while the budget lasts; a budget spent after the first
// window stops there, and the next call carries on; once caught up, a further
// call finds nothing new.
func TestCatchUp(t *testing.T) {
	testutil.NoLeaks(t)
	ctx := t.Context()
	rapid.Check(t, func(rt *rapid.T) {
		src := synthSource(rt, 3)
		st := newStore(t)
		cfg := testConfig(synthPeers, 28, time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC))
		if _, err := Full(ctx, cfg, src, st, day(0), day(1)); err != nil {
			rt.Fatal(err)
		}
		cfg.MaxSpan = 6 * time.Hour

		// A clock that moves 10 minutes per reading: the budget of 25
		// minutes allows one window (began, start, end: 20 min spent, +10
		// longest > 25).
		var now time.Time
		tick := func() time.Time { now = now.Add(10 * time.Minute); return now }
		got, err := CatchUp(ctx, cfg, src, st, day(3), 25*time.Minute, tick)
		if err != nil || len(got) != 1 || !got[0].UpTo.Equal(day(1).Add(6*time.Hour)) || got[0].Gen != 2 {
			rt.Fatalf("budget for one window: %+v, %v", got, err)
		}

		got, err = CatchUp(ctx, cfg, src, st, day(3), time.Hour, nil)
		if err != nil || len(got) != 7 {
			rt.Fatalf("catch-up: %d windows, %v", len(got), err)
		}
		for i, r := range got {
			if want := day(1).Add(time.Duration(i+2) * 6 * time.Hour); !r.UpTo.Equal(want) || r.Gen != uint64(i+3) { //nolint:gosec // small
				rt.Fatalf("window %d: gen %d up to %v, want %v", i, r.Gen, r.UpTo, want)
			}
		}
		if p := current(rt, st); p.m.Current.Gen != 9 || p.ix.End != day(3).Unix() {
			rt.Fatalf("after catch-up: gen %d, end %d", p.m.Current.Gen, p.ix.End)
		}
		if _, err := CatchUp(ctx, cfg, src, st, day(3), time.Hour, nil); !errors.Is(err, ErrUpToDate) {
			rt.Fatalf("caught up: %v", err)
		}
	})
}
