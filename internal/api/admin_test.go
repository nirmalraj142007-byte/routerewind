package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

const testToken = "s3cret-token-value"

// syncBuffer collects log output written from handler goroutines.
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

// requestLine is the last access log line of route.
func (s *syncBuffer) requestLine(t *testing.T, route string) map[string]any {
	t.Helper()
	var found map[string]any
	for line := range strings.Lines(s.String()) {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if m["msg"] == "http request" && m["route"] == route {
			found = m
		}
	}
	if found == nil {
		t.Fatalf("no access log line for %s in:\n%s", route, s.String())
	}
	return found
}

func jsonLogger(w io.Writer) *slog.Logger { return slog.New(slog.NewJSONHandler(w, nil)) }

func request(h http.Handler, method, path, auth, reqBody string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(reqBody))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Origin", "https://example.org")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

var adminEndpoints = []struct{ method, path string }{
	{"GET", "/metrics"},
	{"GET", "/debug/pprof/"},
	{"GET", "/debug/pprof/cmdline"},
	{"GET", "/debug/pprof/profile?seconds=1"},
	{"GET", "/debug/pprof/symbol"},
	{"GET", "/debug/pprof/trace?seconds=0.05"},
	{"GET", "/debug/pprof/heap"},
	{"GET", "/debug/pprof/goroutine"},
	{"GET", "/debug/pprof/allocs"},
	{"POST", "/admin/crash"},
	{"POST", "/admin/swap"},
}

func TestAdminAuth(t *testing.T) {
	testutil.NoLeaks(t)
	var logs syncBuffer
	holder := &serve.Holder{}
	holder.Store(buildTestIndex(t))

	off := NewHandler(testCfg(t), discard(), holder, fstest.MapFS{})
	cfg := testCfg(t)
	cfg.AdminToken = testToken
	on := NewHandler(cfg, jsonLogger(&logs), holder, fstest.MapFS{}, WithExit(func(int) { t.Error("exit called") }))

	for _, e := range adminEndpoints {
		// No token configured: the endpoint does not exist, whatever is sent.
		for _, auth := range []string{"", "Bearer " + testToken, "Bearer "} {
			if rec := request(off, e.method, e.path, auth, `{"confirm":"F7"}`); rec.Code != http.StatusNotFound {
				t.Errorf("off: %s %s auth %q = %d, want 404", e.method, e.path, auth, rec.Code)
			}
		}
		for _, auth := range []string{"", "Bearer wrong", "Bearer " + testToken + "x", testToken, "Basic " + testToken, "Bearer "} {
			rec := request(on, e.method, e.path, auth, `{"confirm":"F7"}`)
			if rec.Code != http.StatusUnauthorized || errorOf(t, rec).Code != "unauthorized" {
				t.Errorf("%s %s auth %q = %d, want 401", e.method, e.path, auth, rec.Code)
			}
		}
	}

	// The right token: every read answers 200.
	for _, e := range adminEndpoints {
		if e.method != http.MethodGet {
			continue
		}
		rec := request(on, e.method, e.path, "Bearer "+testToken, "")
		if rec.Code != http.StatusOK {
			t.Errorf("%s %s = %d %.200s, want 200", e.method, e.path, rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s Cache-Control = %q", e.path, cc)
		}
	}
	request(on, "GET", "/metrics?token="+testToken, "Bearer "+testToken, "")
	if out := logs.String(); strings.Contains(out, testToken) || !strings.Contains(out, "/metrics") {
		t.Errorf("token in the log, or nothing logged:\n%s", out)
	}
}

func TestPprofNotOnDefaultServeMux(t *testing.T) {
	testutil.NoLeaks(t)
	for _, path := range []string{"/debug/pprof/", "/debug/pprof/profile", "/debug/pprof/heap", "/debug/pprof/cmdline", "/debug/pprof/symbol", "/debug/pprof/trace"} {
		_, pattern := http.DefaultServeMux.Handler(httptest.NewRequest(http.MethodGet, path, nil))
		if pattern != "" {
			t.Errorf("%s is registered on http.DefaultServeMux as %q", path, pattern)
		}
	}
}

func TestMetrics(t *testing.T) {
	testutil.NoLeaks(t)
	cfg := testCfg(t)
	cfg.AdminToken = testToken
	holder := &serve.Holder{}
	holder.Store(buildTestIndex(t))
	next := buildTestIndex(t)
	next.Gen = 8
	holder.Store(next)
	h := NewHandler(cfg, discard(), holder, fstest.MapFS{}, WithClock(freshClock))

	// A 5xx: no poller. Two 4xx: a bad lookup here, a missing token below.
	request(h, "POST", "/admin/swap", "Bearer "+testToken, "")
	request(h, "GET", "/metrics", "", "")

	for range 3 {
		request(h, "GET", "/v1/lookup?ip=10.1.2.3&t=1700000100", "", "")
	}
	request(h, "GET", "/v1/lookup?ip=nope&t=1", "", "")

	rec := request(h, "GET", "/metrics", "Bearer "+testToken, "")
	var m metricsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("%d %s: %v", rec.Code, rec.Body.String(), err)
	}
	l := m.Routes["/v1/lookup"]
	if l.Count != 4 || l.Errors4xx != 1 || l.Errors5xx != 0 || l.P50Ms <= 0 || l.P99Ms < l.P95Ms || l.P95Ms < l.P50Ms {
		t.Errorf("/v1/lookup = %+v", l)
	}
	if s := m.Routes["/admin/swap"]; s.Errors4xx != 0 || s.Errors5xx != 1 {
		t.Errorf("/admin/swap = %+v, want one 5xx", s)
	}
	if s := m.Routes["/metrics"]; s.Errors4xx != 1 || s.Errors5xx != 0 {
		t.Errorf("/metrics = %+v, want one 4xx", s)
	}
	for _, key := range []string{`"errors_4xx"`, `"errors_5xx"`} {
		if !strings.Contains(rec.Body.String(), key) {
			t.Errorf("%s missing: %s", key, rec.Body.String())
		}
	}
	if m.Generation != 8 || m.Swaps != 1 || m.FreshnessLagS == nil || *m.FreshnessLagS != 60 || m.Stale || m.Runtime.Goroutines == 0 {
		t.Errorf("metrics = %+v", m)
	}
	if !strings.Contains(rec.Body.String(), `"gc_pause_p99_ms"`) || !strings.Contains(rec.Body.String(), `"gc_cpu_fraction"`) {
		t.Errorf("runtime fields missing: %s", rec.Body.String())
	}
}

func TestCrash(t *testing.T) {
	testutil.NoLeaks(t)
	cfg := testCfg(t)
	cfg.AdminToken = testToken
	exited := make(chan int, 1)
	h := NewHandler(cfg, discard(), NotReady{}, fstest.MapFS{}, WithExit(func(code int) { exited <- code }))

	for _, bad := range []string{"", `{}`, `{"confirm":"yes"}`, `nope`} {
		rec := request(h, "POST", "/admin/crash", "Bearer "+testToken, bad)
		if rec.Code != http.StatusBadRequest || errorOf(t, rec).Code != "confirm_required" {
			t.Errorf("body %q: %d %s", bad, rec.Code, rec.Body.String())
		}
	}
	if len(exited) != 0 {
		t.Fatal("exited without confirmation")
	}

	// Over a real connection: the 202 arrives whole before the exit.
	release := make(chan struct{})
	h = NewHandler(cfg, discard(), NotReady{}, fstest.MapFS{}, WithExit(func(code int) {
		<-release // the process would be gone: the handler never returns
		exited <- code
	}))
	srv := httptest.NewServer(h)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/admin/crash", strings.NewReader(`{"confirm":"F7"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	close(release)
	if err != nil || resp.StatusCode != http.StatusAccepted || string(got) != `{"status":"crashing","stale":false}` {
		t.Errorf("%d %q, %v", resp.StatusCode, got, err)
	}
	if code := <-exited; code != 2 {
		t.Errorf("exit code %d, want 2", code)
	}
}

type swapFunc func(context.Context) error

func (f swapFunc) Swap(ctx context.Context) error { return f(ctx) }

func TestAdminSwap(t *testing.T) {
	testutil.NoLeaks(t)
	cfg := testCfg(t)
	cfg.AdminToken = testToken
	holder := &serve.Holder{}
	holder.Store(buildTestIndex(t))
	swap := func(sw serve.Swapper) *httptest.ResponseRecorder {
		var opts []Option
		if sw != nil {
			opts = append(opts, WithSwapper(sw))
		}
		opts = append(opts, WithClock(freshClock))
		return request(NewHandler(cfg, discard(), holder, fstest.MapFS{}, opts...), "POST", "/admin/swap", "Bearer "+testToken, "")
	}
	ok := swapFunc(func(context.Context) error { return nil })

	if rec := swap(nil); rec.Code != 503 || errorOf(t, rec).Code != "no_poller" {
		t.Errorf("no swapper: %d %s", rec.Code, rec.Body.String())
	}
	if rec := swap(ok); rec.Code != 200 || rec.Body.String() != `{"generation":7,"stale":false}` {
		t.Errorf("swap: %d %s", rec.Code, rec.Body.String())
	}
	if rec := swap(swapFunc(func(context.Context) error { return serve.ErrBusy })); rec.Code != 409 {
		t.Errorf("ErrBusy: %d", rec.Code)
	}
	if rec := swap(swapFunc(func(context.Context) error { return errors.New("boom") })); rec.Code != 500 || strings.Contains(rec.Body.String(), "boom") {
		t.Errorf("failed swap: %d %s", rec.Code, rec.Body.String())
	}
	holder.SetSwapping(true)
	if rec := swap(ok); rec.Code != 409 || errorOf(t, rec).Code != "swap_running" {
		t.Errorf("while swapping: %d %s", rec.Code, rec.Body.String())
	}
}

// R32: /metrics splits each route's latencies into the steady state and the
// swap window, within 5 s before or after a swap's Store, on the handler's
// clock.
func TestMetricsSwapWindows(t *testing.T) {
	testutil.NoLeaks(t)
	cfg := testCfg(t)
	cfg.AdminToken = testToken
	holder := &serve.Holder{}
	ix := buildTestIndex(t)
	holder.Store(ix)
	now := time.Unix(ix.End, 0)
	h := NewHandler(cfg, discard(), holder, fstest.MapFS{}, WithClock(func() time.Time { return now }))
	// at makes n requests s seconds into the test.
	start := now
	at := func(s, n int) {
		now = start.Add(time.Duration(s) * time.Second)
		for range n {
			request(h, "GET", "/readyz", "", "")
		}
	}

	at(0, 3)  // steady
	at(94, 2) // 6 s before the swap: steady
	at(96, 4) // 4 s before: swap
	now = start.Add(100 * time.Second)
	holder.Store(ix) // the swap's Store
	at(103, 5)       // 3 s after: swap
	at(120, 1)       // steady, but too recent to be sure of

	rec := request(h, "GET", "/metrics", "Bearer "+testToken, "")
	var m metricsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("%d %s: %v", rec.Code, rec.Body.String(), err)
	}
	r := m.Routes["/readyz"]
	if r.Count != 15 || r.Windows["steady"].Count != 5 || r.Windows["swap"].Count != 9 || r.Undecided != 1 {
		t.Errorf("count %d, steady %d, swap %d, undecided %d; want 15, 5, 9, 1",
			r.Count, r.Windows["steady"].Count, r.Windows["swap"].Count, r.Undecided)
	}
	if r.Windows["swap"].P99Ms <= 0 {
		t.Errorf("swap p99 = %v", r.Windows["swap"].P99Ms)
	}

	at(200, 0)
	rec = request(h, "GET", "/metrics", "Bearer "+testToken, "")
	m = metricsResponse{}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if r = m.Routes["/readyz"]; r.Windows["steady"].Count != 6 || r.Undecided != 0 {
		t.Errorf("later: steady %d, undecided %d; want 6, 0", r.Windows["steady"].Count, r.Undecided)
	}
}
