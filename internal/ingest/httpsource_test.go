package ingest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/fetch"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

// TestHTTPSource: one file answers 503, 503, 200 and is read on the third
// attempt; one answers 404 and is a coverage gap after one attempt; one
// breaks off mid-body and is re-requested whole; one is 503 every time and
// is given up after 3 attempts. Bodies stream through bzip2.
func TestHTTPSource(t *testing.T) {
	testutil.NoLeaks(t)
	bz, err := os.ReadFile("../mrt/testdata/updates-head.mrt.bz2")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := os.ReadFile("../mrt/testdata/updates-head.mrt")
	if err != nil {
		t.Fatal(err)
	}
	const dir = "/bgpdata/2026.11/UPDATES/"
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		n := hits[r.URL.Path]
		mu.Unlock()
		switch r.URL.Path {
		case dir + "updates.20261107.0000.bz2": // 503, 503, 200
			if n <= 2 {
				http.Error(w, "busy", http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write(bz)
		case dir + "updates.20261107.0015.bz2": // missing
			http.NotFound(w, r)
		case dir + "updates.20261107.0030.bz2": // breaks off, then whole
			if n == 1 {
				conn, buf, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", len(bz))
				_, _ = buf.Write(bz[:len(bz)/2])
				_ = buf.Flush()
				_ = conn.Close()
				return
			}
			_, _ = w.Write(bz)
		default:
			http.Error(w, "down", http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()

	src := &HTTPSource{
		Collector: "route-views2", Base: srv.URL, Client: srv.Client(),
		BackoffBase: time.Millisecond, BackoffCap: 4 * time.Millisecond,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ctx := t.Context()
	files, err := src.Files(ctx, synthDay0.Add(-time.Nanosecond), synthDay0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range files {
		names = append(names, f.Name)
	}
	wantNames := []string{"2026.11/RIBS/rib.20261107.0000.bz2", "2026.11/UPDATES/updates.20261107.0000.bz2",
		"2026.11/UPDATES/updates.20261107.0015.bz2", "2026.11/UPDATES/updates.20261107.0030.bz2",
		"2026.11/UPDATES/updates.20261107.0045.bz2"}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("files %v, want %v", names, wantNames)
	}
	retried, missing, broken, down := files[1], files[2], files[3], files[4]

	for _, f := range []FileRef{retried, broken} {
		rc, err := src.Open(ctx, f)
		if err != nil {
			t.Fatalf("open %s: %v", f.Name, err)
		}
		got, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("read %s: %v", f.Name, err)
		}
		_ = rc.Close()
		if !bytes.Equal(got, plain) {
			t.Fatalf("%s: %d bytes, want the %d decompressed", f.Name, len(got), len(plain))
		}
	}
	if _, err := src.Open(ctx, missing); !errors.Is(err, fetch.ErrMissing) {
		t.Fatalf("open %s: %v, want ErrMissing", missing.Name, err)
	}
	if _, err := src.Open(ctx, down); err == nil || errors.Is(err, fetch.ErrMissing) {
		t.Fatalf("open %s: %v, want a give-up error", down.Name, err)
	}
	for f, want := range map[FileRef]int{retried: 3, missing: 1, broken: 2, down: 3} {
		if got := hits["/bgpdata/"+f.Name]; got != want {
			t.Errorf("%s: %d attempts, want %d", f.Name, got, want)
		}
	}
	if gaps := src.Gaps(); !slices.Equal(gaps, []FileRef{missing}) {
		t.Fatalf("gaps %v, want [%s]", gaps, missing.Name)
	}

	// Through the pipeline: the missing file is a batch that never opened.
	var got []*Batch
	peers := []mrt.PeerKey{{}}
	if _, err := Run(ctx, src, []FileRef{retried, missing}, PipelineConfig{Decoders: 2, Peers: peers}, func(b *Batch) error {
		got = append(got, b)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !got[0].Opened || got[0].Err != nil || got[0].Stats.Updates == 0 || got[0].Stats.CompressedBytes != int64(len(bz)) ||
		got[1].Opened || !errors.Is(got[1].Err, fetch.ErrMissing) {
		t.Fatalf("batches %+v", got)
	}
}

// TestHTTPSourceLatest: the newest listed update file complete by now, from
// now's month or, early in a month, the month before.
func TestHTTPSourceLatest(t *testing.T) {
	testutil.NoLeaks(t)
	pages := map[string]string{
		"/bgpdata/2026.12/UPDATES/": `<a href="?C=N;O=D">Name</a><a href="/bgpdata/2026.12/">Parent</a>` +
			`<a href="updates.20261212.0915.bz2">x</a><a href="updates.20261212.0930.bz2">x</a>` +
			`<a href="updates.20261212.0945.bz2">x</a>`,
		"/bgpdata/2026.11/UPDATES/": `<a href="updates.20261130.2345.bz2">x</a>`,
	}
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		page, ok := pages[r.URL.Path]
		mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, page)
	}))
	defer srv.Close()
	s := &HTTPSource{Collector: fetch.DefaultCollector, Base: srv.URL}
	at := func(v string) time.Time {
		tm, err := time.Parse(time.RFC3339, v)
		if err != nil {
			t.Fatal(err)
		}
		return tm
	}
	for now, want := range map[string]string{
		"2026-12-12T10:05:00Z": "2026-12-12T10:00:00Z", // 09:45 is complete
		"2026-12-12T09:59:59Z": "2026-12-12T09:45:00Z", // 09:45 is still being written
		"2026-12-01T00:20:00Z": "2026-12-01T00:00:00Z", // none complete in December: November's
	} {
		got, err := s.Latest(t.Context(), at(now), DefaultUpdateEvery)
		if err != nil || !got.Equal(at(want)) {
			t.Errorf("Latest at %s = %v, %v; want %s", now, got, err, want)
		}
	}
	mu.Lock()
	pages["/bgpdata/2026.11/UPDATES/"] = ""
	mu.Unlock()
	if _, err := s.Latest(t.Context(), at("2026-12-01T00:20:00Z"), DefaultUpdateEvery); err == nil {
		t.Error("Latest with nothing listed: no error")
	}
}
