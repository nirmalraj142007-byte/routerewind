package ingest

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/manifest"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

// dumpOverHTTP serves the noon dump through a real HTTPSource and everything
// else from memory.
type dumpOverHTTP struct {
	*bzSource
	http *HTTPSource
}

func (s dumpOverHTTP) Open(ctx context.Context, f FileRef) (io.ReadCloser, error) {
	if f.Name == noonDump {
		return s.http.Open(ctx, f)
	}
	return s.bzSource.Open(ctx, f)
}

// TestDumpDownload: an incremental run resyncs at a table dump. One that
// cannot be downloaded (5xx, a timeout, a network error, a body that always
// breaks off) fails the run before anything is published. One the archive does
// not have (404) is skipped, so a dump never published blocks nothing; one
// that fails once and then arrives is used.
func TestDumpDownload(t *testing.T) {
	testutil.NoLeaks(t)
	big := [][]byte{readTestdata(t, "updates.mrt.bz2")}
	dump := readTestdata(t, "rib.mrt.bz2")

	// cut declares the whole dump and sends n bytes of it.
	cut := func(n int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(dump)))
			_, _ = w.Write(dump[:n])
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
	}
	whole := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(dump) }
	var requests atomic.Int64
	for _, tc := range []struct {
		name    string
		serve   http.HandlerFunc
		fails   bool
		resyncs bool
	}{
		{"503 every time", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "busy", http.StatusServiceUnavailable) }, true, false},
		{"429 every time", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "slow down", http.StatusTooManyRequests) }, true, false},
		{"connection dropped", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, true, false},
		{"no response in time", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, true, false},
		{"body breaks off at the start", cut(1), true, false},
		{"body breaks off in the middle", cut(len(dump) / 2), true, false},
		{"body breaks off at the end", cut(len(dump) - 1), true, false},
		{"404, never published", http.NotFound, false, false},
		{"503 once", func(w http.ResponseWriter, r *http.Request) {
			if requests.Add(1) == 1 {
				http.Error(w, "busy", http.StatusServiceUnavailable)
				return
			}
			whole(w, r)
		}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			srv := httptest.NewServer(tc.serve)
			defer srv.Close()
			client := srv.Client()
			client.Transport.(*http.Transport).ResponseHeaderTimeout = 200 * time.Millisecond
			defer client.CloseIdleConnections()
			mem := damagedSource(t, big, [][]byte{dump})
			src := dumpOverHTTP{mem, &HTTPSource{
				Collector: "route-views2", Base: srv.URL, Client: client,
				BackoffBase: time.Millisecond, BackoffCap: 4 * time.Millisecond,
				Log: slog.New(slog.DiscardHandler),
			}}
			st := newStore(t)
			noon := day(0).Add(12 * time.Hour)
			if _, err := Full(ctx, damagedConfig(), src, st, day(0), noon); err != nil {
				t.Fatalf("full: %v", err)
			}
			before := snapshot(t, st)

			res, err := Incremental(ctx, damagedConfig(), src, st, day(1))
			if tc.fails {
				if err == nil {
					t.Fatalf("the run published generation %d without its dump", res.Gen)
				}
				if !maps(before, snapshot(t, st)) {
					t.Error("a failed run wrote something")
				}
				return
			}
			if err != nil {
				t.Fatalf("incremental: %v", err)
			}
			got := current(t, st)
			// The state differs from a run without the dump only if the dump
			// was applied.
			plain := newStore(t)
			without := damagedSource(t, big, nil)
			if _, err := Full(ctx, damagedConfig(), without, plain, day(0), noon); err != nil {
				t.Fatalf("full: %v", err)
			}
			if _, err := Incremental(ctx, damagedConfig(), without, plain, day(1)); err != nil {
				t.Fatalf("incremental: %v", err)
			}
			same := string(got.state) == string(current(t, plain).state)
			if same == tc.resyncs {
				t.Errorf("state as without a dump: %v, want resync %v", same, tc.resyncs)
			}
			if m, _, err := manifest.Read(ctx, st, manifest.Name(testEnv)); err != nil || m.Current.Gen != 2 {
				t.Errorf("manifest: generation %d, %v", m.Current.Gen, err)
			}
		})
	}
}
