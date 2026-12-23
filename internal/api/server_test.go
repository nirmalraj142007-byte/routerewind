package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/config"
	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

type fakeReady struct {
	ready, degraded bool
	gen             uint64
}

func (f fakeReady) Ready() (bool, bool, uint64) { return f.ready, f.degraded, f.gen }

func testCfg(t *testing.T) config.Config {
	t.Helper()
	cfg, err := config.Load(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

func do(t *testing.T, h http.Handler, path string) *http.Response {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Result()
}

func body(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestHandler(t *testing.T) {
	testutil.NoLeaks(t)
	built := fstest.MapFS{"index.html": {Data: []byte("<html>console</html>")}}
	tests := []struct {
		name       string
		ready      Readiness
		static     fstest.MapFS
		path       string
		wantStatus int
		wantBody   string // exact match unless wantSubstr
		wantSubstr bool
		wantCT     string
	}{
		{"healthz", NotReady{}, nil, "/healthz", 200, "ok", false, "text/plain; charset=utf-8"},
		{"readyz not ready", NotReady{}, nil, "/readyz", 503,
			`{"ready":false,"degraded":false,"generation":0}`, false, "application/json"},
		{"readyz ready", fakeReady{ready: true, gen: 7}, nil, "/readyz", 200,
			`{"ready":true,"degraded":false,"generation":7}`, false, "application/json"},
		{"readyz degraded", fakeReady{ready: true, degraded: true, gen: 3}, nil, "/readyz", 200,
			`{"ready":true,"degraded":true,"generation":3}`, false, "application/json"},
		{"console not built", NotReady{}, fstest.MapFS{}, "/", 200,
			"RouteRewind: console not built", true, "text/html; charset=utf-8"},
		{"console built", NotReady{}, built, "/", 200, "<html>console</html>", false, ""},
		{"missing asset", NotReady{}, built, "/assets/nope.js", 404, "", true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			static := tt.static
			if static == nil {
				static = fstest.MapFS{}
			}
			h := NewHandler(testCfg(t), discard(), tt.ready, static)
			resp := do(t, h, tt.path)
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != tt.wantStatus {
				t.Errorf("status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}
			got := body(t, resp)
			if tt.wantSubstr {
				if !strings.Contains(got, tt.wantBody) {
					t.Errorf("body %q does not contain %q", got, tt.wantBody)
				}
			} else if got != tt.wantBody {
				t.Errorf("body = %q, want %q", got, tt.wantBody)
			}
			if tt.wantCT != "" && resp.Header.Get("Content-Type") != tt.wantCT {
				t.Errorf("Content-Type = %q, want %q", resp.Header.Get("Content-Type"), tt.wantCT)
			}
		})
	}
}

func TestHeaders(t *testing.T) {
	testutil.NoLeaks(t)
	h := NewHandler(testCfg(t), discard(), NotReady{}, fstest.MapFS{})
	idRE := regexp.MustCompile(`^[0-9a-f]{16}$`)
	for _, path := range []string{"/healthz", "/readyz", "/", "/missing"} {
		t.Run(path, func(t *testing.T) {
			resp := do(t, h, path)
			defer func() { _ = resp.Body.Close() }()
			want := map[string]string{
				"X-Content-Type-Options":  "nosniff",
				"Referrer-Policy":         "no-referrer",
				"Content-Security-Policy": "default-src 'self'",
			}
			for k, v := range want {
				if got := resp.Header.Get(k); got != v {
					t.Errorf("%s = %q, want %q", k, got, v)
				}
			}
			if id := resp.Header.Get("X-Request-ID"); !idRE.MatchString(id) {
				t.Errorf("X-Request-ID = %q, want 16 hex chars", id)
			}
		})
	}
}

func TestRequestIDUnique(t *testing.T) {
	testutil.NoLeaks(t)
	h := NewHandler(testCfg(t), discard(), NotReady{}, fstest.MapFS{})
	ra := do(t, h, "/healthz")
	defer func() { _ = ra.Body.Close() }()
	rb := do(t, h, "/healthz")
	defer func() { _ = rb.Body.Close() }()
	a, b := ra.Header.Get("X-Request-ID"), rb.Header.Get("X-Request-ID")
	if a == b {
		t.Fatalf("request IDs not unique: %s", a)
	}
}

func TestNewHTTPServer(t *testing.T) {
	testutil.NoLeaks(t)
	srv := NewHTTPServer(testCfg(t), http.NotFoundHandler())
	if srv.Addr != ":8080" || srv.ReadHeaderTimeout != 5*time.Second || srv.ReadTimeout != 10*time.Second ||
		srv.WriteTimeout != 30*time.Second || srv.IdleTimeout != 60*time.Second || srv.MaxHeaderBytes != 1<<16 {
		t.Fatalf("unexpected server settings: %+v", srv)
	}
}

func TestRun(t *testing.T) {
	testutil.NoLeaks(t)
	cfg := testCfg(t)
	cfg.Addr = "127.0.0.1:0"
	srv := NewHTTPServer(cfg, NewHandler(cfg, discard(), NotReady{}, fstest.MapFS{}))
	listening := make(chan net.Addr, 1)
	srv.BaseContext = func(l net.Listener) context.Context { // called once, by Serve
		listening <- l.Addr()
		return context.Background()
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, srv, discard()) }()

	select {
	case addr := <-listening:
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		resp, err := client.Get("http://" + addr.String() + "/healthz")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /healthz = %d", resp.StatusCode)
		}
	case err := <-done:
		t.Fatalf("Run returned %v before serving", err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return within 2s of cancellation")
	}
}

func TestRunListenError(t *testing.T) {
	testutil.NoLeaks(t)
	cfg := testCfg(t)
	cfg.Addr = "127.0.0.1:-1"
	srv := NewHTTPServer(cfg, http.NotFoundHandler())
	ran := false
	step := serve.Step{Name: "after", Timeout: time.Second, Run: func(context.Context) error { ran = true; return nil }}
	if err := Run(t.Context(), srv, discard(), step); err == nil || errors.Is(err, ErrShutdown) {
		t.Fatalf("Run = %v, want the listen error alone", err)
	}
	if !ran {
		t.Error("the shutdown steps did not run after the listener failed")
	}
}
