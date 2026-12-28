package ingest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

// bigOverHTTP serves the 06:00 update file through a real HTTPSource and
// everything else from memory.
type bigOverHTTP struct {
	*bzSource
	http *HTTPSource
}

func (s bigOverHTTP) Open(ctx context.Context, f FileRef) (io.ReadCloser, error) {
	if f.Name == bigUpdates {
		return s.http.Open(ctx, f)
	}
	return s.bzSource.Open(ctx, f)
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// announced declares size bytes, sends b and drops the connection.
func announced(size int, b []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(size))
		_, _ = w.Write(b)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
}

// chunked sends b without announcing a size, and ends it properly or not.
func chunked(b []byte, ends bool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.(http.Flusher).Flush()
		_, _ = w.Write(b)
		w.(http.Flusher).Flush()
		if !ends {
			panic(http.ErrAbortHandler)
		}
	}
}

// untilClose sends b with neither a size nor chunks: the end of the body is
// the end of the connection.
func untilClose(t *testing.T, b []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n")
		_, _ = buf.Write(b)
		_ = buf.Flush()
		_ = conn.Close()
	}
}

// TestUpdateDownload: what an incremental run does with an update file
// depends on whether the bytes received are all the server announced. Fewer is
// a broken download: retried, then the run fails and nothing is published.
// All of them, of a file that is itself cut short, is read once more and then
// recorded as a gap, keeping its verified blocks. With no size announced, a
// body that does not end properly is a broken download, and one that does is
// taken to be the whole file.
func TestUpdateDownload(t *testing.T) {
	testutil.NoLeaks(t)
	ctx := context.Background()
	whole := readTestdata(t, "updates.mrt.bz2")
	n := len(whole)
	six := day(0).Add(6 * time.Hour)

	// run is a Full up to 06:00 and an Incremental over the rest of the day.
	run := func(t *testing.T, src Source) (published, bool, error) {
		t.Helper()
		st := newStore(t)
		if _, err := Full(ctx, damagedConfig(), src, st, day(0), six); err != nil {
			t.Fatalf("full: %v", err)
		}
		before := snapshot(t, st)
		if _, err := Incremental(ctx, damagedConfig(), src, st, day(1)); err != nil {
			return published{}, maps(before, snapshot(t, st)), err
		}
		return current(t, st), false, nil
	}
	// fromMemory is the run when the file is exactly b, however it arrived:
	// what the behaviour for a whole download of b must equal, byte for byte.
	fromMemory := func(t *testing.T, b []byte) published {
		t.Helper()
		p, _, err := run(t, damagedSource(t, [][]byte{b}, nil))
		if err != nil {
			t.Fatalf("from memory: %v", err)
		}
		return p
	}
	intact := fromMemory(t, whole)

	type tc struct {
		name     string
		serve    []http.HandlerFunc // the nth request gets the nth, the last one from then on
		client   http.RoundTripper  // instead of the server
		same     []byte             // nil: the run must fail
		requests int
	}
	var cases []tc
	// Breaks in the first and last few bytes, and in the middle.
	for _, at := range []int{0, 1, 2, 3, 4, 9, 10, 13, 19, n / 2, n - 19, n - 10, n - 5, n - 4, n - 2, n - 1} {
		cases = append(cases,
			tc{name: fmt.Sprintf("size announced, broken at %d", at), serve: []http.HandlerFunc{announced(n, whole[:at])}, requests: 3},
			tc{name: fmt.Sprintf("chunked, broken at %d", at), serve: []http.HandlerFunc{chunked(whole[:at], false)}, requests: 3})
	}
	for _, at := range []int{1, 4, n / 2, n - 1} {
		// The body ends cleanly though bytes are missing: only the sizes tell.
		cases = append(cases, tc{name: fmt.Sprintf("size announced, clean early end at %d", at), requests: 3,
			client: roundTrip(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, ContentLength: int64(n), Request: r,
					Body: io.NopCloser(bytes.NewReader(whole[:at]))}, nil
			})})
		cut := whole[:at]
		cases = append(cases,
			tc{name: fmt.Sprintf("whole file of %d bytes, size announced", at), serve: []http.HandlerFunc{announced(at, cut)}, same: cut, requests: 2},
			tc{name: fmt.Sprintf("whole file of %d bytes, chunked", at), serve: []http.HandlerFunc{chunked(cut, true)}, same: cut, requests: 2},
			tc{name: fmt.Sprintf("whole file of %d bytes, until close", at), serve: []http.HandlerFunc{untilClose(t, cut)}, same: cut, requests: 2})
	}
	cases = append(cases,
		tc{name: "broken once, then whole", serve: []http.HandlerFunc{announced(n, whole[:n-1]), chunked(whole, true)}, same: whole, requests: 2},
		tc{name: "cut short, then broken when downloaded again", requests: 4,
			serve: []http.HandlerFunc{chunked(whole[:n/2], true), announced(n, whole[:1])}})

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var requests atomic.Int64
			client := &http.Client{Transport: c.client}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := int(requests.Add(1)) - 1
				c.serve[min(i, len(c.serve)-1)](w, r)
			}))
			defer srv.Close()
			if c.client == nil {
				client = srv.Client()
			} else {
				rt := c.client
				client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
					requests.Add(1)
					return rt.RoundTrip(r)
				})
			}
			defer client.CloseIdleConnections()
			src := bigOverHTTP{damagedSource(t, [][]byte{whole}, nil), &HTTPSource{
				Collector: "route-views2", Base: srv.URL, Client: client,
				BackoffBase: time.Millisecond, BackoffCap: 2 * time.Millisecond,
				Log: slog.New(slog.DiscardHandler),
			}}
			got, untouched, err := run(t, src)
			if r := int(requests.Load()); r != c.requests {
				t.Errorf("%d requests, want %d", r, c.requests)
			}
			if c.same == nil {
				if err == nil {
					t.Fatalf("published over a broken download (gap at 06:00: %v)", gapAt(t, got, six.Add(time.Minute)))
				}
				if !untouched {
					t.Error("a failed run wrote something")
				}
				return
			}
			if err != nil {
				t.Fatalf("incremental: %v", err)
			}
			want := intact
			if len(c.same) != n {
				want = fromMemory(t, c.same)
				if !gapAt(t, got, six.Add(time.Minute)) {
					t.Error("no gap recorded")
				}
			}
			sameObjects(t, got, want)
		})
	}
}
