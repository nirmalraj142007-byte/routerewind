package serve_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/api"
	"github.com/nirmalraj142007-byte/routerewind/internal/config"
	"github.com/nirmalraj142007-byte/routerewind/internal/manifest"
	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

// startPoller runs a poller over st until the test's cancel.
func startPoller(t *testing.T, p *serve.Poller) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	synctest.Wait()
	return func() {
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

// meta is GET /v1/meta over h.
func meta(t *testing.T, h *serve.Holder) (gen uint64, degraded bool, updates *int64, code string) {
	t.Helper()
	rec := httptest.NewRecorder()
	api.NewHandler(config.Config{}, slog.New(slog.DiscardHandler), h, fstest.MapFS{}).
		ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/meta", nil))
	var body struct {
		Generation uint64 `json:"generation"`
		Degraded   bool   `json:"degraded"`
		Updates    *int64 `json:"updates_processed"`
		Code       string `json:"code_version"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("/v1/meta: %d %s: %v", rec.Code, rec.Body.String(), err)
	}
	return body.Generation, body.Degraded, body.Updates, body.Code
}

// A server that starts while the current generation is corrupt serves the
// newest previous one the manifest names that loads, degraded, and switches to
// the next good generation when there is one (blueprint §5, "Segment": the
// previous generation serves).
func TestPoller_ColdStartFallsBack(t *testing.T) {
	a, b := buildGens(t)
	for _, tc := range []struct {
		name    string
		corrupt map[uint64]bool // of generations 1 to 3
		serves  uint64
	}{
		{"current corrupt", map[uint64]bool{3: true}, 2},
		{"current and previous corrupt", map[uint64]bool{3: true, 2: true}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testutil.NoLeaks(t)
			synctest.Test(t, func(t *testing.T) {
				st := newDir(t)
				for n := uint64(1); n <= 3; n++ {
					seg := segmentBytes(t, b.ix, n)
					if tc.corrupt[n] {
						seg = corrupt(t, seg)
					}
					publish(t, st, n, seg)
				}
				var logs syncBuffer
				h := &serve.Holder{}
				p := &serve.Poller{St: st, Manifest: manifest.Name(env), Holder: h, Interval: 5 * time.Minute,
					Log: slog.New(slog.NewJSONHandler(&logs, nil))}
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				stop := startPoller(t, p)
				defer stop()
				runtime.ReadMemStats(&after)

				ready, degraded, g := h.Ready()
				if !ready || !degraded || g != tc.serves {
					t.Fatalf("cold start: ready %v degraded %v gen %d, want generation %d", ready, degraded, g, tc.serves)
				}
				// The memory of each failed load is collected before the next.
				if n := after.NumForcedGC - before.NumForcedGC; int(n) < len(tc.corrupt) {
					t.Errorf("%d forced collections for %d failed loads", n, len(tc.corrupt))
				}
				if mm := b.mismatches(t, h.Load()); mm != 0 {
					t.Errorf("%d oracle mismatches", mm)
				}
				gen, deg, updates, code := meta(t, h)
				if gen != tc.serves || !deg || updates == nil || *updates != int64(tc.serves) || code != "" { //nolint:gosec // small
					t.Errorf("/v1/meta: generation %d degraded %v updates %v code_version %q", gen, deg, updates, code)
				}
				refused, served := map[float64]bool{}, false
				for _, l := range logLines(t, &logs) {
					switch l["event"] {
					case "swap_failed":
						if e, _ := l["err"].(string); strings.Contains(e, "checksum mismatch") {
							refused[l["gen"].(float64)] = true
						}
					case "fallback":
						served = l["serving_gen"] == float64(tc.serves) && l["refused_gen"] == float64(3)
					}
				}
				if len(refused) != len(tc.corrupt) || !served {
					t.Errorf("refused %v, fallback logged %v: %s", refused, served, logs.String())
				}

				// Still the same while nothing better is published.
				held := h.Snapshot()
				time.Sleep(5 * time.Minute)
				synctest.Wait()
				if _, degraded, _ := h.Ready(); !degraded || h.Snapshot() != held {
					t.Fatal("after a tick: the fallback was not kept")
				}
				publish(t, st, 4, segmentBytes(t, a.ix, 4))
				time.Sleep(5 * time.Minute)
				synctest.Wait()
				if ready, degraded, g := h.Ready(); !ready || degraded || g != 4 {
					t.Fatalf("after generation 4: ready %v degraded %v gen %d", ready, degraded, g)
				}
			})
		})
	}
}

// When nothing the manifest names loads, the server stays not ready and says
// so.
func TestPoller_ColdStartNothingLoads(t *testing.T) {
	testutil.NoLeaks(t)
	a, _ := buildGens(t)
	synctest.Test(t, func(t *testing.T) {
		st := newDir(t)
		for n := uint64(1); n <= 3; n++ {
			publish(t, st, n, corrupt(t, segmentBytes(t, a.ix, n)))
		}
		var logs syncBuffer
		h := &serve.Holder{}
		p := &serve.Poller{St: st, Manifest: manifest.Name(env), Holder: h, Interval: 5 * time.Minute,
			Log: slog.New(slog.NewJSONHandler(&logs, nil))}
		stop := startPoller(t, p)
		defer stop()
		if ready, degraded, g := h.Ready(); ready || !degraded || g != 0 {
			t.Fatalf("ready %v degraded %v gen %d", ready, degraded, g)
		}
		found := false
		for _, l := range logLines(t, &logs) {
			if l["event"] == "no_generation_loads" && l["level"] == "ERROR" {
				found = true
			}
		}
		if !found {
			t.Errorf("no clear error: %s", logs.String())
		}
	})
}
