package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

// conflictsDoc is a conflicts file of n items; nRanked > 0 adds n_ranked and
// the per-item signals, as rrtool writes them since v2.3.
func conflictsDoc(gen uint64, ranking string, n, nRanked int) []byte {
	var items []string
	for i := 1; i <= n; i++ {
		sig := ""
		if nRanked > 0 {
			sig = `,"novel":true,"spread_60s":17,"unrelated":false`
		}
		items = append(items, fmt.Sprintf(`{"rank":%d,"child":"10.%d.0.0/24","child_origins":[64500],"ancestor":"10.0.0.0/8","ancestor_origins":[64501],"start":"2018-04-24T11:05:41Z","end":"2018-04-24T13:01:42Z","peers_seen":3,"addresses":256%s}`, i, i, sig))
	}
	extra := ""
	if nRanked > 0 {
		extra = fmt.Sprintf(`"ranking_commit":"8174bbe","n_ranked":%d,`, nRanked)
	}
	return fmt.Appendf(nil, `{"generation":%d,"ranking":%q,%s"total":%d,"items":[%s]}`, gen, ranking, extra, n, strings.Join(items, ","))
}

func putConflicts(t *testing.T, st store.Store, name string, b []byte) {
	t.Helper()
	if _, err := st.Create(context.Background(), name, bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
}

func newDirStore(t *testing.T) (*store.Dir, string) {
	t.Helper()
	root := t.TempDir()
	st, err := store.NewDir(root)
	if err != nil {
		t.Fatal(err)
	}
	return st, root
}

// holderAt is a serving holder of the test index with generation gen.
func holderAt(t *testing.T, gen uint64) *serve.Holder {
	t.Helper()
	ix := buildTestIndex(t)
	ix.Gen = gen
	h := &serve.Holder{}
	h.Store(ix)
	return h
}

func getConflicts(t *testing.T, h http.Handler, q string) (int, conflictsResponse, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/conflicts"+q, nil))
	var r conflictsResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &r)
	return rec.Code, r, rec.Body.String()
}

func TestConflicts(t *testing.T) {
	testutil.NoLeaks(t)
	st, _ := newDirStore(t)
	// The incident index is generation 1: gen-1.json is revision 0 (an older
	// ranking), gen-1.r1.json revision 1; gen-2.json names a generation the
	// incident dataset does not serve, so it is never chosen.
	putConflicts(t, st, "conflicts/incident-2018/gen-1.json", conflictsDoc(1, "DDR-13@b3bf394", 3, 0))
	putConflicts(t, st, "conflicts/incident-2018/gen-1.r1.json", conflictsDoc(1, "v2.3", 250, 2861))
	putConflicts(t, st, "conflicts/incident-2018/gen-2.json", conflictsDoc(2, "v2.3", 5, 0))
	h := NewHandler(testCfg(t), discard(), holderAt(t, 7), fstest.MapFS{}, WithConflicts(NewConflicts(st)), WithIncident(holderAt(t, 1)))
	get := func(q string) (int, conflictsResponse, string) { return getConflicts(t, h, q) }

	// The highest revision of the serving generation; paging by rank offset.
	code, r, body := get("?dataset=incident-2018&limit=5")
	if code != 200 || r.Generation != 1 || r.Revision != 1 || r.Ranking != "v2.3" || r.RankingCommit != "8174bbe" ||
		r.Total != 2861 || r.Listed != 250 || len(r.Items) != 5 || r.Items[0].Rank != 1 {
		t.Fatalf("first page: %d %s", code, body)
	}
	if it := r.Items[0]; it.Novel == nil || !*it.Novel || it.Spread60 == nil || *it.Spread60 != 17 || it.Unrelated == nil || *it.Unrelated {
		t.Fatalf("per-item signals: %s", body)
	}
	if r.NextCursor == nil || *r.NextCursor != "5" {
		t.Fatalf("next_cursor = %v, want 5", r.NextCursor)
	}
	_, r, _ = get("?dataset=incident-2018&limit=100&cursor=200")
	if len(r.Items) != 50 || r.Items[0].Rank != 201 || r.NextCursor != nil {
		t.Fatalf("last page: %d items, first rank %d, next %v", len(r.Items), r.Items[0].Rank, r.NextCursor)
	}
	_, r, _ = get("?dataset=incident-2018&cursor=250")
	if len(r.Items) != 0 || r.NextCursor != nil {
		t.Fatalf("cursor at the last listed item: %+v", r)
	}
	if _, r, _ = get("?dataset=incident-2018"); len(r.Items) != defaultConflictsLimit {
		t.Fatalf("default limit gave %d items", len(r.Items))
	}

	for _, q := range []string{
		"?dataset=incident-2018&limit=0", "?dataset=incident-2018&limit=101", "?dataset=incident-2018&limit=x",
		"?dataset=incident-2018&cursor=-1", "?dataset=incident-2018&cursor=abc", "?dataset=incident-2018&cursor=251",
	} {
		if code, _, body := get(q); code != http.StatusBadRequest || !strings.Contains(body, `"error"`) {
			t.Errorf("%s: %d %s, want 400", q, code, body)
		}
	}
	if code, _, body := get("?dataset=nope"); code != http.StatusNotFound || !strings.Contains(body, "unknown_dataset") {
		t.Errorf("unknown dataset: %d %s, want 404", code, body)
	}
	// current has no file yet.
	if code, _, _ := get(""); code != http.StatusServiceUnavailable {
		t.Errorf("current without a file: %d, want 503", code)
	}
	// Cached: a file removed after the first read is still served.
	if err := st.Delete(context.Background(), "conflicts/incident-2018/gen-1.r1.json"); err != nil {
		t.Fatal(err)
	}
	if code, r, _ := get("?dataset=incident-2018&limit=1"); code != 200 || r.Revision != 1 {
		t.Errorf("cached read: %d revision %d", code, r.Revision)
	}
}

// A legacy file (no n_ranked) answers its own total; without the incident
// segment the incident dataset is unknown here too, as on /v1/lookup.
func TestConflictsLegacyFile(t *testing.T) {
	testutil.NoLeaks(t)
	st, _ := newDirStore(t)
	putConflicts(t, st, "conflicts/incident-2018/gen-1.json", conflictsDoc(1, "DDR-13@b3bf394", 3, 0))
	h := NewHandler(testCfg(t), discard(), holderAt(t, 7), fstest.MapFS{}, WithConflicts(NewConflicts(st)))
	if code, _, body := getConflicts(t, h, "?dataset=incident-2018"); code != http.StatusNotFound {
		t.Fatalf("incident without its segment: %d %s, want 404", code, body)
	}
	h = NewHandler(testCfg(t), discard(), holderAt(t, 7), fstest.MapFS{}, WithConflicts(NewConflicts(st)), WithIncident(holderAt(t, 1)))
	code, r, body := getConflicts(t, h, "?dataset=incident-2018")
	if code != 200 || r.Total != 3 || r.Listed != 3 || r.Revision != 0 || r.Items[0].Novel != nil || strings.Contains(body, "spread_60s") {
		t.Fatalf("legacy file: %d %s", code, body)
	}
}

func TestConflictsCurrentFollowsGeneration(t *testing.T) {
	testutil.NoLeaks(t)
	st, _ := newDirStore(t)
	putConflicts(t, st, "conflicts/current/gen-7.json", conflictsDoc(7, "v2.3", 2, 2))
	holder := holderAt(t, 7)
	h := NewHandler(testCfg(t), discard(), holder, fstest.MapFS{}, WithConflicts(NewConflicts(st)))
	if code, r, body := getConflicts(t, h, "?dataset=current"); code != 200 || r.Generation != 7 || len(r.Items) != 2 {
		t.Fatalf("%d %s", code, body)
	}
	// A new generation re-reads the store and picks the newer file.
	putConflicts(t, st, "conflicts/current/gen-8.json", conflictsDoc(8, "v2.3", 1, 1))
	holder.Store(holderAt(t, 8).Load())
	if code, r, body := getConflicts(t, h, ""); code != 200 || r.Generation != 8 || len(r.Items) != 1 {
		t.Fatalf("after swap: %d %s", code, body)
	}
}

// The highest generation at or below the serving one is served, with the
// file's own window; a file of a generation not yet serving is not.
func TestConflictsCurrentOlderFile(t *testing.T) {
	testutil.NoLeaks(t)
	st, _ := newDirStore(t)
	doc := bytes.Replace(conflictsDoc(1, "v2.3", 3, 3), []byte(`"ranking":"v2.3",`), []byte(`"ranking":"v2.3","from":"2026-11-07T00:00:00Z","to":"2026-12-05T00:00:00Z",`), 1)
	putConflicts(t, st, "conflicts/current/gen-1.json", doc)
	putConflicts(t, st, "conflicts/current/gen-49.json", conflictsDoc(49, "v2.3", 1, 1))
	holder := holderAt(t, 48)
	h := NewHandler(testCfg(t), discard(), holder, fstest.MapFS{}, WithConflicts(NewConflicts(st)))
	code, r, body := getConflicts(t, h, "?dataset=current&limit=2")
	if code != 200 || r.Generation != 1 || r.From != "2026-11-07T00:00:00Z" || r.To != "2026-12-05T00:00:00Z" || len(r.Items) != 2 || r.Total != 3 {
		t.Fatalf("serving 48: %d %s, want generation 1 with its own window", code, body)
	}
	holder.Store(holderAt(t, 49).Load())
	if code, r, body := getConflicts(t, h, "?dataset=current"); code != 200 || r.Generation != 49 {
		t.Fatalf("serving 49: %d %s", code, body)
	}
}

// "No file" is remembered for a short time, then the store is read again.
func TestConflictsNegativeCache(t *testing.T) {
	testutil.NoLeaks(t)
	st, _ := newDirStore(t)
	var mu sync.Mutex
	now := time.Unix(1_800_000_000, 0)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	h := NewHandler(testCfg(t), discard(), holderAt(t, 7), fstest.MapFS{}, WithConflicts(NewConflicts(st, WithConflictsClock(clock))))
	if code, _, _ := getConflicts(t, h, ""); code != http.StatusServiceUnavailable {
		t.Fatalf("no file: %d, want 503", code)
	}
	putConflicts(t, st, "conflicts/current/gen-7.json", conflictsDoc(7, "v2.3", 2, 2))
	if code, _, _ := getConflicts(t, h, ""); code != http.StatusServiceUnavailable {
		t.Fatalf("within the miss TTL: %d, want 503 (remembered)", code)
	}
	mu.Lock()
	now = now.Add(conflictsMissTTL + time.Second)
	mu.Unlock()
	if code, r, body := getConflicts(t, h, ""); code != 200 || r.Generation != 7 {
		t.Fatalf("after the miss TTL: %d %s", code, body)
	}
}

// A store that cannot read the chosen file, a file over the cap and a file
// that is not JSON are internal errors, and are not cached.
func TestConflictsErrors(t *testing.T) {
	testutil.NoLeaks(t)
	t.Run("store error", func(t *testing.T) {
		st, root := newDirStore(t)
		putConflicts(t, st, "conflicts/current/gen-7.json", conflictsDoc(7, "v2.3", 2, 2))
		// The object's generation sidecar is corrupt: the real directory
		// store fails Attrs and Read.
		sidecar := filepath.Join(root, "conflicts", "current", "gen-7.json.gen")
		if err := os.WriteFile(sidecar, []byte("not a number"), 0o600); err != nil {
			t.Fatal(err)
		}
		h := NewHandler(testCfg(t), discard(), holderAt(t, 7), fstest.MapFS{}, WithConflicts(NewConflicts(st)))
		if code, _, body := getConflicts(t, h, ""); code != http.StatusInternalServerError || !strings.Contains(body, "internal_error") {
			t.Fatalf("%d %s, want 500", code, body)
		}
		if err := os.WriteFile(sidecar, []byte("1"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, body := getConflicts(t, h, ""); code != 200 {
			t.Fatalf("after the store recovers: %d %s (an error must not be cached)", code, body)
		}
	})
	t.Run("size cap", func(t *testing.T) {
		st, _ := newDirStore(t)
		doc := conflictsDoc(7, "v2.3", 2, 2)
		putConflicts(t, st, "conflicts/current/gen-7.json", doc)
		h := NewHandler(testCfg(t), discard(), holderAt(t, 7), fstest.MapFS{}, WithConflicts(NewConflicts(st, WithConflictsCap(int64(len(doc)-1)))))
		if code, _, body := getConflicts(t, h, ""); code != http.StatusInternalServerError {
			t.Fatalf("%d %s, want 500", code, body)
		}
	})
	t.Run("bad JSON", func(t *testing.T) {
		st, _ := newDirStore(t)
		putConflicts(t, st, "conflicts/current/gen-7.json", []byte(`{"generation":7,"items":[{"rank":`))
		h := NewHandler(testCfg(t), discard(), holderAt(t, 7), fstest.MapFS{}, WithConflicts(NewConflicts(st)))
		if code, _, body := getConflicts(t, h, ""); code != http.StatusInternalServerError {
			t.Fatalf("%d %s, want 500", code, body)
		}
	})
}

// Requests race generation swaps (run with -race): every answer is a whole
// file of a generation at or below one that was serving.
func TestConflictsConcurrentSwap(t *testing.T) {
	testutil.NoLeaks(t)
	st, _ := newDirStore(t)
	const gens = 12
	for g := uint64(1); g <= gens; g += 2 { // odd generations only: even ones fall back
		putConflicts(t, st, fmt.Sprintf("conflicts/current/gen-%d.json", g), conflictsDoc(g, "v2.3", int(g), int(g)))
	}
	holder := holderAt(t, 1)
	h := NewHandler(testCfg(t), discard(), holder, fstest.MapFS{}, WithConflicts(NewConflicts(st)))
	ixs := make([]*serve.Holder, gens+1)
	for g := range ixs {
		ixs[g] = holderAt(t, uint64(g))
	}

	var wg sync.WaitGroup
	var answers atomic.Int64
	done := make(chan struct{})
	errs := make(chan string, 64)
	for range 8 {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				code, r, body := getConflicts(t, h, "?limit=100")
				answers.Add(1)
				var msg string
				switch {
				case code != 200:
					msg = fmt.Sprintf("%d %s", code, body)
				case r.Generation%2 != 1 || r.Generation > gens || len(r.Items) != int(r.Generation) || r.Total != int(r.Generation):
					msg = "inconsistent answer: " + body
				}
				if msg != "" {
					select {
					case errs <- msg:
					default: // enough reported
					}
				}
			}
		})
	}
	for g := 1; g <= gens; g++ {
		holder.Store(ixs[g].Load())
		// 16 more answers before the next swap, so that every generation
		// is read, however slow the machine.
		for seen := answers.Load(); answers.Load() < seen+16; {
			runtime.Gosched()
		}
	}
	close(done)
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	if code, r, body := getConflicts(t, h, ""); code != 200 || r.Generation != gens-1 {
		t.Fatalf("serving %d: %d %s, want generation %d", gens, code, body, gens-1)
	}
}

// blockingStore is a real store whose List waits for its context to be
// cancelled, then takes lag more to return.
type blockingStore struct {
	store.Store
	lag   time.Duration
	lists atomic.Int64 // started
	ended atomic.Int64
}

func (b *blockingStore) List(ctx context.Context, _ string) ([]string, error) {
	b.lists.Add(1)
	defer b.ended.Add(1)
	<-ctx.Done()
	time.Sleep(b.lag)
	return nil, ctx.Err()
}

// isClosed reports whether ch is closed.
func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// Stop cancels a read that is in progress, Stopped waits for it to end, the
// requests waiting for it get an answer, and no read starts afterwards. The
// clock is fake: were the read not cancelled, it would end after its own 10 s.
func TestConflictsStop(t *testing.T) {
	testutil.NoLeaks(t)
	dir, _ := newDirStore(t)
	synctest.Test(t, func(t *testing.T) {
		const lag = time.Second
		st := &blockingStore{Store: dir, lag: lag}
		c := NewConflicts(st)
		h := NewHandler(testCfg(t), discard(), holderAt(t, 7), fstest.MapFS{}, WithConflicts(c))

		// The request that starts the read leaves; another waits on.
		leaving, leave := context.WithCancel(t.Context())
		left := make(chan struct{})
		go func() {
			defer close(left)
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/conflicts", nil).WithContext(leaving))
		}()
		synctest.Wait()
		waiting := make(chan int, 1)
		go func() {
			code, _, _ := getConflicts(t, h, "")
			waiting <- code
		}()
		synctest.Wait()
		leave()
		<-left
		synctest.Wait()
		if n := st.lists.Load(); n != 1 || st.ended.Load() != 0 {
			t.Fatalf("%d reads started, %d ended; want one shared read that outlives its first request", n, st.ended.Load())
		}
		if isClosed(c.Stopped()) {
			t.Fatal("stopped before Stop")
		}

		start := time.Now()
		c.Stop()
		c.Stop() // harmless
		synctest.Wait()
		if isClosed(c.Stopped()) {
			t.Fatal("Stopped closed while the read is still running")
		}
		<-c.Stopped()
		if took := time.Since(start); took != lag || st.ended.Load() != 1 {
			t.Errorf("stopped after %v with %d reads ended, want %v and 1", took, st.ended.Load(), lag)
		}
		if code := <-waiting; code != http.StatusServiceUnavailable {
			t.Errorf("waiting request: %d, want 503", code)
		}
		if code, _, body := getConflicts(t, h, ""); code != http.StatusServiceUnavailable || !strings.Contains(body, "shutting down") {
			t.Errorf("after Stop: %d %s, want 503", code, body)
		}
		if n := st.lists.Load(); n != 1 {
			t.Errorf("%d reads started, want none after Stop", n)
		}
	})
}

// With nothing to wait for, Stopped is closed at once, and what is cached is
// still served.
func TestConflictsStopIdle(t *testing.T) {
	testutil.NoLeaks(t)
	st, _ := newDirStore(t)
	putConflicts(t, st, "conflicts/current/gen-7.json", conflictsDoc(7, "v2.3", 2, 2))
	c := NewConflicts(st)
	h := NewHandler(testCfg(t), discard(), holderAt(t, 7), fstest.MapFS{}, WithConflicts(c))
	if code, _, body := getConflicts(t, h, ""); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	c.Stop()
	if !isClosed(c.Stopped()) {
		t.Fatal("Stopped not closed although nothing is being read")
	}
	if code, r, body := getConflicts(t, h, ""); code != 200 || r.Generation != 7 {
		t.Fatalf("cached, after Stop: %d %s", code, body)
	}
}
