package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

func buildTestIndex(t testing.TB) *index.Index {
	t.Helper()
	const base, end = int64(1_700_000_000), int64(1_700_001_000)
	parent := netip.MustParsePrefix("10.0.0.0/8")
	child := netip.MustParsePrefix("10.1.0.0/16")
	ix, err := index.Build(base, end, []reduce.Change{
		{T: uint32(base + 10), Prefix: parent, Set: 1, PeersSeen: 17},
		{T: uint32(base + 60), Prefix: child, Set: 2, PeersSeen: 3},
		{T: uint32(base + 200), Prefix: child, Set: 0},
	}, indextest.Sets(), []index.Interval{{Start: uint32(base + 500), End: uint32(base + 600)}})
	if err != nil {
		t.Fatal(err)
	}
	ix.Gen = 7
	return ix
}

func TestLookup(t *testing.T) {
	testutil.NoLeaks(t)
	cfg := testCfg(t)
	var holder serve.Holder
	h := NewHandler(cfg, discard(), &holder, fstest.MapFS{}, WithClock(freshClock))
	serverTimingRE := regexp.MustCompile(`^app;dur=\d+\.\d{2}$`)

	// 503 before an index is loaded.
	resp := do(t, h, "/v1/lookup?ip=10.1.2.3&t=1700000100")
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("before load status = %d, want 503", resp.StatusCode)
	}
	if st := resp.Header.Get("Server-Timing"); !serverTimingRE.MatchString(st) {
		t.Errorf("before load Server-Timing = %q, want app;dur=<ms with 2 decimals>", st)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	wantNotReady := `{"error":{"code":"not_ready","message":"index is not loaded"}}`
	if got := body(t, resp); got != wantNotReady {
		t.Errorf("before load body = %s, want %s", got, wantNotReady)
	}

	ix := buildTestIndex(t)
	holder.Store(ix)

	// Hit with Unix seconds and RFC 3339 produce identical exact JSON.
	wantHit := `{"ip":"10.1.2.3","t":"2023-11-14T22:15:00Z","dataset":"current","prefix":"10.1.0.0/16","origins":[64497],"since":"2023-11-14T22:14:20Z","until":"2023-11-14T22:16:40Z","gap":false,"stale":false,"peers_seen":3,"peers_total":17,"collector":"route-views2","generation":7,"time_basis":"collector receive time","semantics":"announced as seen by 3 of 17 peers; whole-second resolution; collector receive time"}`
	for _, q := range []string{
		"/v1/lookup?ip=10.1.2.3&t=1700000100",
		"/v1/lookup?ip=10.1.2.3&t=2023-11-14T22:15:00Z&dataset=current",
	} {
		t.Run("hit/"+q, func(t *testing.T) {
			r := do(t, h, q)
			defer func() { _ = r.Body.Close() }()
			if r.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", r.StatusCode)
			}
			if ct := r.Header.Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q", ct)
			}
			if st := r.Header.Get("Server-Timing"); !serverTimingRE.MatchString(st) {
				t.Errorf("Server-Timing = %q, want app;dur=<ms with 2 decimals>", st)
			}
			if xg := r.Header.Get("X-Generation"); xg != "7" {
				t.Errorf("X-Generation = %q, want 7", xg)
			}
			if st := r.Header.Get("Server-Timing"); !serverTimingRE.MatchString(st) {
				t.Errorf("Server-Timing = %q, want app;dur=<ms with 2 decimals>", st)
			}
			if csp := r.Header.Get("Content-Security-Policy"); csp != "default-src 'self'" {
				t.Errorf("Content-Security-Policy = %q, want default-src 'self'", csp)
			}
			if got := body(t, r); got != wantHit {
				t.Errorf("body =\n%s\nwant\n%s", got, wantHit)
			}
		})
	}

	// Miss: prefix is null, peers_seen is null, origins is [].
	t.Run("miss", func(t *testing.T) {
		r := do(t, h, "/v1/lookup?ip=8.8.8.8&t=1700000100")
		defer func() { _ = r.Body.Close() }()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", r.StatusCode)
		}
		if xg := r.Header.Get("X-Generation"); xg != "7" {
			t.Errorf("X-Generation = %q, want 7", xg)
		}
		if st := r.Header.Get("Server-Timing"); !serverTimingRE.MatchString(st) {
			t.Errorf("Server-Timing = %q, want app;dur=<ms with 2 decimals>", st)
		}
		wantMiss := `{"ip":"8.8.8.8","t":"2023-11-14T22:15:00Z","dataset":"current","prefix":null,"origins":[],"since":"","until":"","gap":false,"stale":false,"peers_seen":null,"peers_total":17,"collector":"route-views2","generation":7,"time_basis":"collector receive time","semantics":"no announcement seen by any of 17 peers; whole-second resolution; collector receive time"}`
		if got := body(t, r); got != wantMiss {
			t.Errorf("body =\n%s\nwant\n%s", got, wantMiss)
		}
	})

	// Inside the coverage gap [base+500, base+600): "gap": true, for a hit
	// and a miss; just outside it, false.
	for _, tc := range []struct {
		q   string
		gap bool
	}{
		{"/v1/lookup?ip=10.9.9.9&t=1700000500", true},
		{"/v1/lookup?ip=10.9.9.9&t=1700000599", true},
		{"/v1/lookup?ip=8.8.8.8&t=1700000550", true},
		{"/v1/lookup?ip=10.9.9.9&t=1700000499", false},
		{"/v1/lookup?ip=10.9.9.9&t=1700000600", false},
	} {
		t.Run("gap/"+tc.q, func(t *testing.T) {
			r := do(t, h, tc.q)
			defer func() { _ = r.Body.Close() }()
			var got map[string]any
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				t.Fatal(err)
			}
			if r.StatusCode != http.StatusOK || got["gap"] != tc.gap {
				t.Errorf("status %d, gap %v, want 200 and %v", r.StatusCode, got["gap"], tc.gap)
			}
		})
	}
	// A hit from a segment without peers_seen (version 1 or 2): unknown.
	t.Run("peers_seen_unknown", func(t *testing.T) {
		var old serve.Holder
		ix := buildTestIndex(t)
		ix.PeersSeen = make([]uint8, len(ix.Ev)) // as Load gives a version-2 segment
		old.Store(ix)
		r := do(t, NewHandler(cfg, discard(), &old, fstest.MapFS{}), "/v1/lookup?ip=10.1.2.3&t=1700000100")
		defer func() { _ = r.Body.Close() }()
		var got lookupResponse
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if got.Prefix == nil || got.PeersSeen != nil || !strings.Contains(got.Semantics, "not recorded") {
			t.Errorf("prefix %v, peers_seen %v, semantics %q", got.Prefix, got.PeersSeen, got.Semantics)
		}
	})
	// A hit on the parent: all 17 peers.
	t.Run("peers_seen", func(t *testing.T) {
		r := do(t, h, "/v1/lookup?ip=10.9.9.9&t=1700000100")
		defer func() { _ = r.Body.Close() }()
		var got lookupResponse
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if got.PeersSeen == nil || *got.PeersSeen != 17 || got.Semantics != "announced as seen by 17 of 17 peers; whole-second resolution; collector receive time" {
			t.Errorf("peers_seen %v, semantics %q", got.PeersSeen, got.Semantics)
		}
	})

	// Error codes.
	for _, tc := range []struct {
		name       string
		path       string
		wantStatus int
		wantBody   string
	}{
		{
			name:       "bad_ip",
			path:       "/v1/lookup?ip=nope&t=1",
			wantStatus: http.StatusBadRequest,
			wantBody:   `{"error":{"code":"bad_ip","message":"ip must be a valid IPv4 address (only IPv4 is indexed)","field":"ip"}}`,
		},
		{
			name:       "missing_ip",
			path:       "/v1/lookup?t=1",
			wantStatus: http.StatusBadRequest,
			wantBody:   `{"error":{"code":"bad_ip","message":"ip must be a valid IPv4 address (only IPv4 is indexed)","field":"ip"}}`,
		},
		{
			name:       "ipv6_rejected",
			path:       "/v1/lookup?ip=2001:db8::1&t=1700000100",
			wantStatus: http.StatusBadRequest,
			wantBody:   `{"error":{"code":"bad_ip","message":"only IPv4 addresses are indexed","field":"ip"}}`,
		},
		{
			name:       "bad_t",
			path:       "/v1/lookup?ip=8.8.8.8&t=not-a-time",
			wantStatus: http.StatusBadRequest,
			wantBody:   `{"error":{"code":"bad_t","message":"t must be RFC 3339 or integer Unix seconds","field":"t"}}`,
		},
		{
			name:       "missing_t",
			path:       "/v1/lookup?ip=8.8.8.8",
			wantStatus: http.StatusBadRequest,
			wantBody:   `{"error":{"code":"bad_t","message":"t must be RFC 3339 or integer Unix seconds","field":"t"}}`,
		},
		{
			name:       "outside_window_before",
			path:       "/v1/lookup?ip=8.8.8.8&t=1699999999",
			wantStatus: http.StatusUnprocessableEntity,
			wantBody:   `{"error":{"code":"outside_window","message":"t=2023-11-14T22:13:19Z is outside the index window [2023-11-14T22:13:20Z, 2023-11-14T22:30:00Z)","field":"t"}}`,
		},
		{
			name:       "outside_window_at_end",
			path:       "/v1/lookup?ip=8.8.8.8&t=1700001000",
			wantStatus: http.StatusUnprocessableEntity,
			wantBody:   `{"error":{"code":"outside_window","message":"t=2023-11-14T22:30:00Z is outside the index window [2023-11-14T22:13:20Z, 2023-11-14T22:30:00Z)","field":"t"}}`,
		},
		{
			name:       "unknown_dataset",
			path:       "/v1/lookup?ip=8.8.8.8&t=1700000100&dataset=incident-2018",
			wantStatus: http.StatusNotFound,
			wantBody:   `{"error":{"code":"unknown_dataset","message":"unknown dataset \"incident-2018\"","field":"dataset"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := do(t, h, tc.path)
			defer func() { _ = r.Body.Close() }()
			if r.StatusCode != tc.wantStatus {
				t.Errorf("status = %d, want %d", r.StatusCode, tc.wantStatus)
			}
			if ct := r.Header.Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q", ct)
			}
			if st := r.Header.Get("Server-Timing"); !serverTimingRE.MatchString(st) {
				t.Errorf("Server-Timing = %q, want app;dur=<ms with 2 decimals>", st)
			}
			if got := body(t, r); got != tc.wantBody {
				t.Errorf("body =\n%s\nwant\n%s", got, tc.wantBody)
			}
		})
	}
}

func TestProp_LookupMatchesIndex(t *testing.T) {
	testutil.NoLeaks(t)
	cfg := testCfg(t)
	rapid.Check(t, func(rt *rapid.T) {
		c := indextest.Cases().Draw(rt, "case")
		ix, err := index.Build(c.Base, c.End, c.Changes, c.Sets, nil)
		if err != nil {
			rt.Fatal(err)
		}
		ix.Gen = rapid.Uint64Range(1, 1000).Draw(rt, "gen")

		var holder serve.Holder
		holder.Store(ix)
		h := NewHandler(cfg, discard(), &holder, fstest.MapFS{})

		for _, q := range indextest.Queries(c).Draw(rt, "queries") {
			url := fmt.Sprintf("/v1/lookup?ip=%s&t=%s", q.IP.String(), time.Unix(q.T, 0).UTC().Format(time.RFC3339))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
			res := rec.Result()
			if !q.IP.Unmap().Is4() {
				_ = res.Body.Close()
				if res.StatusCode != http.StatusBadRequest {
					rt.Fatalf("%s (IPv6): status %d, want 400", url, res.StatusCode)
				}
				continue
			}
			want, err := ix.Lookup(q.IP, q.T)
			if err != nil {
				_ = res.Body.Close()
				rt.Fatal(err)
			}
			if res.StatusCode != http.StatusOK {
				_ = res.Body.Close()
				rt.Fatalf("%s: status %d", url, res.StatusCode)
			}
			var got lookupResponse
			if err := json.NewDecoder(res.Body).Decode(&got); err != nil {
				_ = res.Body.Close()
				rt.Fatal(err)
			}
			_ = res.Body.Close()

			// The dataset's own peer count: the most peers any event was
			// seen by, or RR_PEERS_TOTAL when the index records none.
			wantPeers := serve.IndexPeers(ix)
			if wantPeers == 0 {
				wantPeers = cfg.PeersTotal
			}
			if got.Generation != ix.Gen || got.Collector != cfg.Collector || got.PeersTotal != wantPeers || got.Gap != want.Gap {
				rt.Fatalf("metadata mismatch: %+v", got)
			}
			if want.Found {
				if got.Prefix == nil || *got.Prefix != want.Prefix.String() || !slices.Equal(got.Origins, want.Origins) ||
					got.PeersSeen == nil || *got.PeersSeen != int(want.PeersSeen) {
					rt.Fatalf("%s: got %+v, want %+v", url, got, want)
				}
				// A hit is seen by at least one peer and at most all of them.
				if *got.PeersSeen < 1 || *got.PeersSeen > got.PeersTotal {
					rt.Fatalf("%s: peers_seen %d of %d", url, *got.PeersSeen, got.PeersTotal)
				}
			} else if got.Prefix != nil || got.PeersSeen != nil || len(got.Origins) != 0 || got.Since != "" || got.Until != "" {
				rt.Fatalf("%s: miss got %+v", url, got)
			}
		}
	})
}

func TestLookupCancelledContext(t *testing.T) {
	testutil.NoLeaks(t)
	cfg := testCfg(t)
	var holder serve.Holder
	holder.Store(buildTestIndex(t))
	h := NewHandler(cfg, discard(), &holder, fstest.MapFS{})

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/v1/lookup?ip=10.1.2.3&t=1700000100", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	resp := rec.Result()
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("cancelled request status = %d, want 503", resp.StatusCode)
	}
}
