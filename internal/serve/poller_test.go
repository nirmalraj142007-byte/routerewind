package serve_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/api"
	"github.com/nirmalraj142007-byte/routerewind/internal/config"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/manifest"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/querygen"
	"github.com/nirmalraj142007-byte/routerewind/internal/segment"
	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

const env = "test"

// testSHA is the code version the test manifests record.
const testSHA = "8f7435f0773ef87dc5b60700fa06dbfaced9014d"

// gen is one prebuilt generation's index and its oracle: the real fixture
// (internal/mrt/testdata) built over [base, end).
type gen struct {
	ix      *index.Index
	sets    [][]uint32
	qs      []oracle.Query
	answers []oracle.Answer
}

const fixtureBase = indextest.FixtureUpdatesAt - 60

// buildGens builds the fixture twice, with windows ending a minute and two
// minutes after the updates, so that the two generations answer the same
// queries differently (Until is the window's end for an open interval).
func buildGens(t *testing.T) (a, b gen) {
	t.Helper()
	changes, sets := indextest.Fixture(t, fixtureBase)
	qs, err := querygen.Differential(1, fixtureBase, indextest.FixtureUpdatesAt+60, changes, 2_000)
	if err != nil {
		t.Fatal(err)
	}
	indextest.MixFixtureQueries(qs, fixtureBase)
	mk := func(end int64) gen {
		ix, err := index.Build(fixtureBase, end, changes, sets, nil)
		if err != nil {
			t.Fatal(err)
		}
		answers, err := oracle.LookupBatch(context.Background(), oracle.FromChanges(end, changes), qs, 4)
		if err != nil {
			t.Fatal(err)
		}
		return gen{ix: ix, sets: sets, qs: qs, answers: answers}
	}
	return mk(indextest.FixtureUpdatesAt + 60), mk(indextest.FixtureUpdatesAt + 120)
}

func same(r index.Result, a oracle.Answer, sets [][]uint32) bool {
	return r.Found == a.Found && r.Prefix == a.Prefix && r.Since == a.Since && r.Until == a.End &&
		r.PeersSeen == a.PeersSeen && slices.Equal(r.Origins, sets[a.Set])
}

// mismatches counts the queries ix answers differently from g's oracle.
func (g gen) mismatches(t *testing.T, ix *index.Index) int {
	t.Helper()
	n := 0
	for i, q := range g.qs {
		r, err := ix.Lookup(q.IP, q.T)
		if err != nil || !same(r, g.answers[i], g.sets) {
			n++
		}
	}
	return n
}

// segmentBytes is g's index written as generation n.
func segmentBytes(t testing.TB, ix *index.Index, n uint64) []byte {
	t.Helper()
	var buf bytes.Buffer
	if _, _, err := segment.Write(&buf, ix, segment.Meta{Gen: n}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// publish stores b as generation n's segment and commits the manifest naming
// it, with the peer list peers, as the ingest job does.
func publish(t testing.TB, st store.Store, n uint64, b []byte, peers ...string) {
	t.Helper()
	ctx := context.Background()
	seg := manifest.SegmentName(env, n, [32]byte{byte(n), byte(n >> 8)}) //nolint:gosec // truncation intended: a name tag
	if _, err := st.Create(ctx, seg, bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
	prev, objGen, err := manifest.Read(ctx, st, manifest.Name(env))
	if err != nil {
		t.Fatal(err)
	}
	m := manifest.Manifest{Schema: manifest.Schema, WindowDays: 28, CodeVersion: testSHA, Peers: peers,
		Current: manifest.GenRef{Gen: n, Segment: seg, State: "state/test/unused.bin", ChangesIndexed: 7, UpdatesProcessed: int64(n)}} //nolint:gosec // n is small
	if prev.Current.Gen != 0 && prev.Current.Gen == n-1 {
		m.Previous = append([]manifest.GenRef{prev.Current}, prev.Previous...)
		m.Previous = m.Previous[:min(len(m.Previous), manifest.MaxPrevious)]
	}
	if err := manifest.Commit(ctx, st, manifest.Name(env), m, objGen); err != nil {
		t.Fatal(err)
	}
}

// gatedStore is a real Dir store whose ReaderAt waits while a gate is set,
// so a test can hold the poller in the middle of a load.
type gatedStore struct {
	store.Store
	mu   sync.Mutex
	gate chan struct{}
}

func (g *gatedStore) setGate(c chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.gate = c
}

func (g *gatedStore) ReaderAt(ctx context.Context, name string) (store.ReaderAtCloser, store.Attrs, error) {
	g.mu.Lock()
	gate := g.gate
	g.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, store.Attrs{}, ctx.Err()
		}
	}
	return g.Store.ReaderAt(ctx, name)
}

func newDir(t *testing.T) *store.Dir {
	t.Helper()
	d, err := store.NewDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// logLines decodes the JSON log lines that carry an event attribute.
func logLines(t *testing.T, buf *syncBuffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	sc := bufio.NewScanner(strings.NewReader(buf.String()))
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("log line %q: %v", sc.Text(), err)
		}
		if _, ok := m["event"]; ok {
			out = append(out, m)
		}
	}
	return out
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// metaSwapping is what GET /v1/meta says of swapping.
func metaSwapping(t *testing.T, h http.Handler) bool {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/meta", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/meta: %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Generation uint64 `json:"generation"`
		Swapping   *bool  `json:"swapping"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Swapping == nil {
		t.Fatalf("/v1/meta body %s: %v", rec.Body.String(), err)
	}
	return *body.Swapping
}

// The poller on a fake clock (synctest bubble), Interval 5 min: gen 1 is
// cold-loaded at once; gen 2, published later, is served after the next tick
// and not before; a reader that took gen 1 keeps answering from gen 1; while
// a swap runs, Trigger and Swap say ErrBusy and /v1/meta says swapping, and
// only then.
func TestPoller_SwapOnTick(t *testing.T) {
	testutil.NoLeaks(t)
	a, b := buildGens(t)
	synctest.Test(t, func(t *testing.T) {
		st := &gatedStore{Store: newDir(t)}
		publish(t, st, 1, segmentBytes(t, a.ix, 1))

		var logs syncBuffer
		h := &serve.Holder{}
		p := &serve.Poller{St: st, Manifest: manifest.Name(env), Holder: h, Interval: 5 * time.Minute,
			Log: slog.New(slog.NewJSONHandler(&logs, nil)), Started: time.Now()}
		cfg, err := config.Load(func(string) string { return "" })
		if err != nil {
			t.Fatal(err)
		}
		handler := api.NewHandler(cfg, slog.New(slog.DiscardHandler), h, fstest.MapFS{}, api.WithSwapper(p))

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- p.Run(ctx) }()
		synctest.Wait()

		reader := h.Snapshot() // a request that started on gen 1
		if reader == nil || reader.Index.Gen != 1 || h.Swaps() != 0 {
			t.Fatalf("after the cold load: %+v, swaps %d", reader, h.Swaps())
		}
		if metaSwapping(t, handler) {
			t.Error("/v1/meta swapping before any swap")
		}

		publish(t, st, 2, segmentBytes(t, b.ix, 2))
		time.Sleep(5*time.Minute - time.Second)
		synctest.Wait()
		if g := h.Load().Gen; g != 1 {
			t.Fatalf("gen %d served before the tick", g)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		now := h.Snapshot()
		if now.Index.Gen != 2 || h.Swaps() != 1 {
			t.Fatalf("after the tick: gen %d, swaps %d", now.Index.Gen, h.Swaps())
		}
		if now.Meta.UpdatesProcessed == nil || *now.Meta.UpdatesProcessed != 2 || now.Meta.ChangesIndexed != 7 || now.Meta.CodeVersion != testSHA {
			t.Errorf("meta of gen 2 = %+v, want the manifest's", now.Meta)
		}
		// The reader still holds gen 1, intact, and answers as gen 1's oracle.
		if reader.Index.Gen != 1 || reader == now {
			t.Fatalf("held snapshot changed: gen %d", reader.Index.Gen)
		}
		if n := a.mismatches(t, reader.Index); n != 0 {
			t.Errorf("held gen 1: %d oracle mismatches", n)
		}
		if n := b.mismatches(t, now.Index); n != 0 {
			t.Errorf("gen 2: %d oracle mismatches", n)
		}
		if a.mismatches(t, now.Index) == 0 {
			t.Fatal("the two generations answer alike; the test proves nothing")
		}

		// A swap in progress, held inside the segment read.
		gate := make(chan struct{})
		st.setGate(gate)
		publish(t, st, 3, segmentBytes(t, a.ix, 3))
		if err := p.Trigger(); err != nil {
			t.Fatalf("Trigger: %v", err)
		}
		synctest.Wait()
		if !p.Busy() || !h.Swapping() || !metaSwapping(t, handler) {
			t.Fatalf("mid-swap: busy %v, swapping %v", p.Busy(), h.Swapping())
		}
		if err := p.Trigger(); !errors.Is(err, serve.ErrBusy) {
			t.Errorf("Trigger while busy: %v, want ErrBusy", err)
		}
		if err := p.Swap(ctx); !errors.Is(err, serve.ErrBusy) {
			t.Errorf("Swap while busy: %v, want ErrBusy", err)
		}
		if g := h.Load().Gen; g != 2 {
			t.Fatalf("mid-swap serves gen %d, want 2", g)
		}
		close(gate)
		st.setGate(nil)
		synctest.Wait()
		if g := h.Load().Gen; g != 3 || h.Swapping() || p.Busy() || metaSwapping(t, handler) {
			t.Fatalf("after the swap: gen %d, swapping %v, busy %v", g, h.Swapping(), p.Busy())
		}

		// Swap with nothing newer loads the held generation again and
		// stores it: a real swap. Trigger and the ticks do not.
		before, swaps := h.Snapshot(), h.Swaps()
		if err := p.Trigger(); err != nil {
			t.Fatalf("Trigger with nothing new: %v", err)
		}
		synctest.Wait()
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if h.Snapshot() != before || h.Swaps() != swaps {
			t.Fatal("a tick or Trigger swapped with nothing new")
		}
		if err := p.Swap(ctx); err != nil {
			t.Errorf("Swap with nothing new: %v", err)
		}
		now = h.Snapshot()
		if now == before || now.Index == before.Index || now.Index.Gen != 3 || h.Swaps() != swaps+1 {
			t.Errorf("forced swap: gen %d, swaps %d -> %d, same index %v",
				now.Index.Gen, swaps, h.Swaps(), now.Index == before.Index)
		}
		if n := a.mismatches(t, now.Index); n != 0 {
			t.Errorf("reloaded gen 3: %d oracle mismatches", n)
		}

		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run: %v", err)
		}

		var events []string
		for _, l := range logLines(t, &logs) {
			events = append(events, l["event"].(string))
			for _, k := range []string{"gen", "read_ms", "crc_ms", "lpm_ms", "validate_ms", "bytes"} {
				if _, ok := l[k]; !ok {
					t.Errorf("%s log lacks %s: %v", l["event"], k, l)
				}
			}
			if _, ok := l["since_start_ms"]; ok != (l["event"] == "coldload") {
				t.Errorf("since_start_ms on %s: %v", l["event"], ok)
			}
		}
		if want := []string{"coldload", "swap", "swap", "swap"}; !slices.Equal(events, want) {
			t.Errorf("events %v, want %v", events, want)
		}
	})
}

// corrupt flips one byte in the ev section of a segment.
func corrupt(t *testing.T, b []byte) []byte {
	t.Helper()
	secs, err := segment.Sections(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	out := slices.Clone(b)
	for _, s := range secs {
		if s.Kind == segment.KindEv {
			if s.Length == 0 {
				t.Fatal("empty ev section")
			}
			out[s.Offset+s.Length/2] ^= 0x40
			return out
		}
	}
	t.Fatal("no ev section")
	return nil
}

// A corrupt generation is never served: the poller keeps gen 2, reports
// degraded, does not count a swap, and tries again at every tick; the next
// good generation clears degraded.
func TestPoller_CorruptGenerationKeepsOld(t *testing.T) {
	testutil.NoLeaks(t)
	a, b := buildGens(t)
	synctest.Test(t, func(t *testing.T) {
		st := newDir(t)
		publish(t, st, 1, segmentBytes(t, a.ix, 1))
		publish(t, st, 2, segmentBytes(t, b.ix, 2))
		var logs syncBuffer
		h := &serve.Holder{}
		p := &serve.Poller{St: st, Manifest: manifest.Name(env), Holder: h, Interval: 5 * time.Minute,
			Log: slog.New(slog.NewJSONHandler(&logs, nil))}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- p.Run(ctx) }()
		synctest.Wait()
		held := h.Snapshot()
		if held.Index.Gen != 2 {
			t.Fatalf("cold load: gen %d", held.Index.Gen)
		}
		swaps := h.Swaps()

		publish(t, st, 3, corrupt(t, segmentBytes(t, a.ix, 3)))
		for tick := range 2 {
			time.Sleep(5 * time.Minute)
			synctest.Wait()
			ready, degraded, g := h.Ready()
			if !ready || !degraded || g != 2 || h.Snapshot() != held || h.Swaps() != swaps || h.Swapping() {
				t.Fatalf("tick %d: ready %v degraded %v gen %d swaps %d", tick, ready, degraded, g, h.Swaps())
			}
		}
		if err := p.Swap(ctx); err == nil || !errors.Is(err, segment.ErrChecksum) {
			t.Errorf("Swap to the corrupt gen: %v, want a checksum error", err)
		}
		if n := b.mismatches(t, h.Load()); n != 0 {
			t.Errorf("kept gen 2: %d oracle mismatches", n)
		}

		publish(t, st, 4, segmentBytes(t, a.ix, 4))
		if err := p.Swap(ctx); err != nil {
			t.Fatal(err)
		}
		if ready, degraded, g := h.Ready(); !ready || degraded || g != 4 || h.Swaps() != swaps+1 {
			t.Fatalf("after gen 4: ready %v degraded %v gen %d swaps %d", ready, degraded, g, h.Swaps())
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		failed := 0
		for _, l := range logLines(t, &logs) {
			if l["event"] == "swap_failed" {
				failed++
				if l["gen"] != float64(3) || l["serving_gen"] != float64(2) {
					t.Errorf("swap_failed log %v", l)
				}
			}
		}
		if failed != 3 {
			t.Errorf("%d swap_failed logs, want 3 (two ticks, one Swap)", failed)
		}
	})
}

// Run stops when its context is cancelled in the middle of a load, and the
// held generation stays; nothing is left running (synctest fails a test that
// leaves a goroutine of its bubble blocked).
func TestPoller_CancelMidLoad(t *testing.T) {
	testutil.NoLeaks(t)
	a, _ := buildGens(t)
	synctest.Test(t, func(t *testing.T) {
		st := &gatedStore{Store: newDir(t)}
		publish(t, st, 1, segmentBytes(t, a.ix, 1))
		h := &serve.Holder{}
		p := &serve.Poller{St: st, Manifest: manifest.Name(env), Holder: h, Interval: 5 * time.Minute,
			Log: slog.New(slog.DiscardHandler)}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- p.Run(ctx) }()
		synctest.Wait()

		st.setGate(make(chan struct{})) // never opened
		publish(t, st, 2, segmentBytes(t, a.ix, 2))
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if !h.Swapping() {
			t.Fatal("not swapping")
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if ready, degraded, g := h.Ready(); !ready || degraded || g != 1 || h.Swapping() {
			t.Fatalf("after cancel: ready %v degraded %v gen %d swapping %v", ready, degraded, g, h.Swapping())
		}
	})
}

// R26: 64 readers look up against the oracle while the poller makes exactly
// stressSwaps swaps between two prebuilt generations, one every 10 ms or as
// fast as loads allow (-race in CI). Count-based, not time-based: a slow
// runner takes longer but checks the same thing. After every swap the test
// waits for the readers to do at least another 1,024 lookups, so each
// generation is read before the next replaces it.
// Each reader loads the snapshot once per "request" and answers every query
// of it from that snapshot: zero mismatches means no reader ever saw a mix of
// two generations or a half-loaded one.
func TestPoller_SwapStress(t *testing.T) {
	testutil.NoLeaks(t)
	if testing.Short() {
		t.Skip("stress")
	}
	const stressSwaps = 50
	a, b := buildGens(t)
	byEnd := map[int64]gen{a.ix.End: a, b.ix.End: b}
	// Segments for every generation the loop can publish, built beforehand
	// (the header carries the generation, so each is written for its own).
	segs := make(map[uint64][]byte)
	for n := uint64(1); n <= stressSwaps+1; n++ {
		ix := a.ix
		if n%2 == 0 {
			ix = b.ix
		}
		segs[n] = segmentBytes(t, ix, n)
	}
	st := newDir(t)
	publish(t, st, 1, segs[1])
	h := &serve.Holder{}
	p := &serve.Poller{St: st, Manifest: manifest.Name(env), Holder: h, Interval: time.Hour,
		Log: slog.New(slog.DiscardHandler)}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	for h.Snapshot() == nil {
		select {
		case err := <-done:
			t.Fatalf("poller stopped before the first generation: %v", err)
		default:
			runtime.Gosched()
		}
	}

	var lookups, mismatches atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for r := range 64 {
		wg.Go(func() {
			for i := r; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				snap := h.Snapshot() // one Load per request
				g := byEnd[snap.Index.End]
				// A request of 16 queries, all answered from snap.
				for k := range 16 {
					j := (i*16 + k) % len(g.qs)
					q := g.qs[j]
					res, err := snap.Index.Lookup(q.IP, q.T)
					lookups.Add(1)
					if err != nil || !same(res, g.answers[j], g.sets) {
						if mismatches.Add(1) <= 5 {
							t.Errorf("gen %d: %v: %+v, oracle %+v (%v)", snap.Index.Gen, q, res, g.answers[j], err)
						}
					}
				}
			}
		})
	}

	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	overlapped := 0 // swaps during which readers did lookups
	for n := uint64(2); n <= stressSwaps+1; n++ {
		<-tick.C
		publish(t, st, n, segs[n])
		before := lookups.Load()
		if err := p.Swap(ctx); err != nil {
			t.Fatal(err) // only this loop triggers polls: never ErrBusy
		}
		after := lookups.Load()
		if after > before {
			overlapped++
		}
		if g := h.Load().Gen; g != n {
			t.Fatalf("after Swap: gen %d, want %d", g, n)
		}
		for lookups.Load() < after+1024 {
			runtime.Gosched()
		}
	}
	close(stop)
	wg.Wait()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	t.Logf("%d swaps (%d with lookups running during the load), %d lookups by 64 readers, %d mismatches",
		h.Swaps(), overlapped, lookups.Load(), mismatches.Load())
	if h.Swaps() != stressSwaps {
		t.Errorf("%d swaps, want %d", h.Swaps(), stressSwaps)
	}
	if mismatches.Load() != 0 {
		t.Errorf("%d oracle mismatches", mismatches.Load())
	}
}

// TestPoller_PeersTotal: a generation's peer count is its manifest's peer
// list; with none listed, the most peers any event of its index was seen by.
func TestPoller_PeersTotal(t *testing.T) {
	testutil.NoLeaks(t)
	a, _ := buildGens(t)
	fromIndex := serve.IndexPeers(a.ix)
	if fromIndex == 0 {
		t.Fatal("fixture has no peers_seen")
	}
	listed := []string{}
	for i := range fromIndex + 2 {
		listed = append(listed, fmt.Sprintf("192.0.2.%d", i+1))
	}
	for _, tc := range []struct {
		name  string
		peers []string
		want  int
	}{
		{"manifest", listed, len(listed)},
		{"index", nil, fromIndex},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st := newDir(t)
				publish(t, st, 1, segmentBytes(t, a.ix, 1), tc.peers...)
				h := &serve.Holder{}
				p := &serve.Poller{St: st, Manifest: manifest.Name(env), Holder: h, Interval: 5 * time.Minute,
					Log: slog.New(slog.DiscardHandler), Started: time.Now()}
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan error, 1)
				go func() { done <- p.Run(ctx) }()
				synctest.Wait()
				snap := h.Snapshot()
				cancel()
				if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				if snap == nil || snap.Meta.PeersTotal != tc.want {
					t.Fatalf("snapshot %+v, want peers_total %d", snap, tc.want)
				}
			})
		})
	}
}

// A forced reload of the held generation that fails leaves it serving and does
// not mark the server degraded: it is still the newest one.
func TestPoller_FailedReloadNotDegraded(t *testing.T) {
	testutil.NoLeaks(t)
	a, _ := buildGens(t)
	synctest.Test(t, func(t *testing.T) {
		dir := newDir(t)
		publish(t, dir, 1, segmentBytes(t, a.ix, 1))
		st := &failingStore{Store: dir}
		h := &serve.Holder{}
		p := &serve.Poller{St: st, Manifest: manifest.Name(env), Holder: h, Interval: 5 * time.Minute,
			Log: slog.New(slog.DiscardHandler)}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- p.Run(ctx) }()
		synctest.Wait()
		held := h.Snapshot()

		st.fail.Store(true)
		if err := p.Swap(ctx); !errors.Is(err, errUnreadable) {
			t.Errorf("Swap: %v, want errUnreadable", err)
		}
		if ready, degraded, g := h.Ready(); !ready || degraded || g != 1 || h.Snapshot() != held || h.Swaps() != 0 {
			t.Errorf("ready %v degraded %v gen %d swaps %d", ready, degraded, g, h.Swaps())
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

var errUnreadable = errors.New("unreadable")

// failingStore is a real Dir store whose segment opens fail while fail is set.
type failingStore struct {
	store.Store
	fail atomic.Bool
}

func (f *failingStore) ReaderAt(ctx context.Context, name string) (store.ReaderAtCloser, store.Attrs, error) {
	if f.fail.Load() && strings.HasPrefix(name, "segments/") {
		return nil, store.Attrs{}, errUnreadable
	}
	return f.Store.ReaderAt(ctx, name)
}
