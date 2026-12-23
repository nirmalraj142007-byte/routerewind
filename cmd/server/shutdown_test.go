package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/api"
	"github.com/nirmalraj142007-byte/routerewind/internal/config"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

// heldStore is a real store whose List returns only when its context is
// cancelled, and not before release is closed.
type heldStore struct {
	store.Store
	started   chan struct{} // closed by the only List
	cancelled chan struct{} // closed when List's context is done
	release   chan struct{}
	ended     atomic.Bool
}

func (s *heldStore) List(ctx context.Context, _ string) ([]string, error) {
	defer s.ended.Store(true)
	close(s.started)
	<-ctx.Done()
	close(s.cancelled)
	<-s.release
	return nil, ctx.Err()
}

// emptyHolder serves a generation without any prefix.
func emptyHolder(t *testing.T) *serve.Holder {
	t.Helper()
	ix, err := index.Build(1000, 2000, nil, indextest.Sets(), nil)
	if err != nil {
		t.Fatal(err)
	}
	h := &serve.Holder{}
	h.Store(ix)
	return h
}

// The server's own steps after the drain, on a fake clock: they wait for a
// conflicts read that takes a while to stop, and give up on one that hangs
// after serve.LoaderTimeout, so that the shutdown stays in its budget.
func TestShutdownStepsWaitForConflictsRead(t *testing.T) {
	testutil.NoLeaks(t)
	dir, err := store.NewDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		takes, want time.Duration
		ok          bool
	}{
		{"stops", time.Second, time.Second, true},
		{"hangs", time.Hour, serve.LoaderTimeout, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st := &heldStore{Store: dir, started: make(chan struct{}), cancelled: make(chan struct{}), release: make(chan struct{})}
				conflicts := api.NewConflicts(st)
				h := api.NewHandler(cfg, slog.New(slog.DiscardHandler), emptyHolder(t), fstest.MapFS{}, api.WithConflicts(conflicts))
				answered := make(chan struct{})
				go func() {
					defer close(answered)
					h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/conflicts", nil))
				}()
				<-st.started
				release := time.AfterFunc(tc.takes, func() { close(st.release) })

				polled := make(chan struct{})
				start := time.Now()
				err := serve.Shutdown(t.Context(), shutdownSteps(func() { close(polled) }, polled, conflicts)...)
				if took := time.Since(start); (err == nil) != tc.ok || took != tc.want || st.ended.Load() != tc.ok {
					t.Errorf("Shutdown = %v after %v, read ended %v; want ok %v after %v", err, took, st.ended.Load(), tc.ok, tc.want)
				}
				if release.Stop() { // let the hung read go
					close(st.release)
				}
				<-answered
			})
		})
	}
}

// The server's own shutdown over a real connection: a conflicts read whose
// client has gone, so that the HTTP drain has nothing to wait for, is
// cancelled and has ended before Run returns.
func TestShutdownWaitsForConflictsRead(t *testing.T) {
	testutil.NoLeaks(t)
	dir, err := store.NewDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st := &heldStore{Store: dir, started: make(chan struct{}), cancelled: make(chan struct{}), release: make(chan struct{})}
	cfg, err := config.Load(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	cfg.Addr = "127.0.0.1:0"
	holder := emptyHolder(t)
	log := slog.New(slog.DiscardHandler)
	conflicts := api.NewConflicts(st)
	srv := api.NewHTTPServer(cfg, api.NewHandler(cfg, log, holder, fstest.MapFS{}, api.WithConflicts(conflicts)))
	listening := make(chan net.Addr, 1)
	srv.BaseContext = func(l net.Listener) context.Context {
		listening <- l.Addr()
		return context.Background()
	}
	// Stands for the poller.
	pollCtx, cancelPoll := context.WithCancel(t.Context())
	polled := make(chan struct{})
	go func() { defer close(polled); <-pollCtx.Done() }()

	ctx, sigterm := context.WithCancel(t.Context())
	defer sigterm()
	ran := make(chan error, 1)
	go func() {
		err := api.Run(ctx, srv, log, shutdownSteps(cancelPoll, polled, conflicts)...)
		if !st.ended.Load() {
			t.Error("Run returned while the conflicts read was still running")
		}
		ran <- err
	}()

	reqCtx, hangUp := context.WithCancel(t.Context())
	defer hangUp()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+(<-listening).String()+"/v1/conflicts", nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	requested := make(chan struct{})
	go func() {
		defer close(requested)
		if resp, err := client.Do(req); err == nil {
			_ = resp.Body.Close()
			t.Errorf("status %d, want the request abandoned", resp.StatusCode)
		}
	}()
	<-st.started
	hangUp()
	<-requested

	sigterm()
	select {
	case <-st.cancelled:
	case <-time.After(serve.ShutdownBudget):
		t.Error("the shutdown did not cancel the conflicts read")
	}
	close(st.release)
	if err := <-ran; err != nil {
		t.Errorf("Run = %v, want a clean shutdown", err)
	}
}
