package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/config"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

// freshClock is one minute after the end of buildTestIndex's window.
func freshClock() time.Time { return time.Unix(1_700_001_060, 0) }

func withLookup(of func(*index.Index) lookupFunc) Option {
	return func(s *server) { s.lookupOf = of }
}

// slowLookup is the real index, each lookup delayed by d. It waits in a loop,
// time.Sleep being far coarser than the delays used here.
func slowLookup(d time.Duration) Option {
	return withLookup(func(ix *index.Index) lookupFunc {
		return func(ip netip.Addr, t int64) (index.Result, error) {
			for began := time.Now(); time.Since(began) < d; {
				runtime.Gosched()
			}
			return ix.Lookup(ip, t)
		}
	})
}

func testHandler(t testing.TB, cfg config.Config, opts ...Option) http.Handler {
	t.Helper()
	holder := &serve.Holder{}
	holder.Store(buildTestIndex(t))
	return NewHandler(cfg, discard(), holder, fstest.MapFS{}, append([]Option{WithClock(freshClock)}, opts...)...)
}

// pairsBody is a request of n pairs; pair(i) is the JSON of the i-th.
func pairsBody(n int, pair func(i int) string) string {
	var b strings.Builder
	b.WriteString(`{"dataset":"current","pairs":[`)
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(pair(i))
	}
	b.WriteString(`]}`)
	return b.String()
}

func goodPair(int) string { return `{"ip":"10.1.2.3","t":1700000100}` }

func post(h http.Handler, path, contentType string, reqBody io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, reqBody)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func errorOf(t *testing.T, rec *httptest.ResponseRecorder) apiError {
	t.Helper()
	var e errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	return e.Error
}

func TestEnrichInOrderAndSameAsLookup(t *testing.T) {
	testutil.NoLeaks(t)
	cfg := testCfg(t)
	cfg.RequestTimeout = time.Minute // the race detector is slow
	h := testHandler(t, cfg)

	ips := []string{"10.1.2.3", "10.9.9.9", "8.8.8.8", "::ffff:10.1.0.1"}
	times := []string{`1700000005`, `1700000100`, `"1700000550"`, `"2023-11-14T22:18:20Z"`}
	pick := func(i int) (string, string) { return ips[i%len(ips)], times[(i/len(ips)+i/1000)%len(times)] }

	rec := post(h, "/v1/enrich", "application/json; charset=utf-8", strings.NewReader(pairsBody(10_000, func(i int) string {
		ip, at := pick(i)
		return fmt.Sprintf(`{"ip":%q,"t":%s}`, ip, at)
	})))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %.300s", rec.Code, rec.Body.String())
	}
	if !strings.HasPrefix(rec.Header().Get("Server-Timing"), "app;dur=") || rec.Header().Get("X-Generation") != "7" {
		t.Errorf("headers = %v", rec.Header())
	}
	var got struct {
		Generation uint64           `json:"generation"`
		Stale      bool             `json:"stale"`
		Results    []map[string]any `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Generation != 7 || got.Stale || len(got.Results) != 10_000 {
		t.Fatalf("generation %d, stale %v, %d results", got.Generation, got.Stale, len(got.Results))
	}

	// Every result is what /v1/lookup says for that pair, minus collector.
	want := map[string]string{}
	for i, result := range got.Results {
		ip, at := pick(i)
		path := "/v1/lookup?ip=" + ip + "&t=" + strings.Trim(at, `"`)
		w, ok := want[path]
		if !ok {
			r := do(t, h, path)
			var m map[string]any
			err := json.NewDecoder(r.Body).Decode(&m)
			_ = r.Body.Close()
			if err != nil || r.StatusCode != http.StatusOK || m["collector"] == nil {
				t.Fatalf("%s: status %d, %v, %v", path, r.StatusCode, m, err)
			}
			delete(m, "collector")
			b, _ := json.Marshal(m)
			w, want[path] = string(b), string(b)
		}
		if b, _ := json.Marshal(result); string(b) != w {
			t.Fatalf("results[%d] = %s\nlookup %s = %s", i, b, path, w)
		}
	}
	if len(want) != len(ips)*len(times) {
		t.Fatalf("exercised %d distinct pairs, want %d", len(want), len(ips)*len(times))
	}
}

func TestEnrichErrors(t *testing.T) {
	testutil.NoLeaks(t)
	h := testHandler(t, testCfg(t))
	at := func(n int, bad string) func(int) string {
		return func(i int) string {
			if i == n {
				return bad
			}
			return goodPair(i)
		}
	}
	const js = "application/json"
	tests := []struct {
		name, contentType, body string
		status                  int
		code, field             string
	}{
		{"too many", js, pairsBody(10_001, goodPair), 422, "too_many_pairs", "pairs"},
		{"too many, rest never decoded", js, strings.TrimSuffix(pairsBody(10_000, goodPair), "]}") + ",garbage", 422, "too_many_pairs", "pairs"},
		{"text/plain", "text/plain", pairsBody(1, goodPair), 415, "unsupported_media_type", ""},
		{"no content type", "", pairsBody(1, goodPair), 415, "unsupported_media_type", ""},
		{"unknown field", js, `{"pairs":[],"extra":1}`, 400, "bad_request", ""},
		{"unknown pair field", js, `{"pairs":[{"ip":"8.8.8.8","t":1,"x":1}]}`, 400, "bad_request", ""},
		{"not json", js, `nope`, 400, "bad_request", ""},
		{"empty body", js, ``, 400, "bad_request", ""},
		{"truncated", js, `{"pairs":[`, 400, "bad_request", ""},
		{"array", js, `[]`, 400, "bad_request", ""},
		{"no pairs", js, `{"dataset":"current"}`, 400, "bad_request", ""},
		{"pairs null", js, `{"pairs":null}`, 400, "bad_request", ""},
		{"pairs twice", js, `{"pairs":[],"pairs":[]}`, 400, "bad_request", ""},
		{"trailing data", js, `{"pairs":[]}{}`, 400, "bad_request", ""},
		{"unknown dataset", js, `{"dataset":"incident-2018","pairs":[]}`, 404, "unknown_dataset", "dataset"},
		{"bad ip at 37", js, pairsBody(100, at(37, `{"ip":"nope","t":1700000100}`)), 400, "bad_ip", "pairs[37].ip"},
		{"ipv6", js, pairsBody(3, at(2, `{"ip":"2001:db8::1","t":1700000100}`)), 400, "bad_ip", "pairs[2].ip"},
		{"null pair", js, pairsBody(3, at(1, `null`)), 400, "bad_ip", "pairs[1].ip"},
		{"bad t", js, pairsBody(3, at(1, `{"ip":"8.8.8.8","t":"yesterday"}`)), 400, "bad_t", "pairs[1].t"},
		{"fractional t", js, pairsBody(3, at(1, `{"ip":"8.8.8.8","t":1700000100.5}`)), 400, "bad_t", "pairs[1].t"},
		{"missing t", js, pairsBody(3, at(0, `{"ip":"8.8.8.8"}`)), 400, "bad_t", "pairs[0].t"},
		{"outside window", js, pairsBody(9, at(5, `{"ip":"8.8.8.8","t":1700001000}`)), 422, "outside_window", "pairs[5].t"},
		{"first bad pair wins", js, pairsBody(9, func(i int) string {
			switch i {
			case 3:
				return `{"ip":"8.8.8.8","t":1}`
			case 4:
				return `{"ip":"x","t":1700000100}`
			}
			return goodPair(i)
		}), 422, "outside_window", "pairs[3].t"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := post(h, "/v1/enrich", tt.contentType, strings.NewReader(tt.body))
			e := errorOf(t, rec)
			if rec.Code != tt.status || e.Code != tt.code || e.Field != tt.field {
				t.Errorf("%d %+v, want %d %s %q", rec.Code, e, tt.status, tt.code, tt.field)
			}
		})
	}

	if rec := post(h, "/v1/enrich", js, strings.NewReader(`{"pairs":[]}`)); rec.Code != 200 ||
		rec.Body.String() != `{"generation":7,"stale":false,"results":[]}` {
		t.Errorf("empty pairs: %d %s", rec.Code, rec.Body.String())
	}
	r := do(t, h, "/v1/enrich")
	defer func() { _ = r.Body.Close() }()
	if r.StatusCode != http.StatusMethodNotAllowed || r.Header.Get("Allow") != "POST" {
		t.Errorf("GET /v1/enrich = %d, Allow %q", r.StatusCode, r.Header.Get("Allow"))
	}
	var empty serve.Holder
	rec := post(NewHandler(testCfg(t), discard(), &empty, fstest.MapFS{}), "/v1/enrich", js, strings.NewReader(pairsBody(1, goodPair)))
	if rec.Code != http.StatusServiceUnavailable || errorOf(t, rec).Code != "not_ready" {
		t.Errorf("before load: %d %s", rec.Code, rec.Body.String())
	}
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

func TestEnrichBodyCap(t *testing.T) {
	testutil.NoLeaks(t)
	h := testHandler(t, testCfg(t))
	big := `{"dataset":"` + strings.Repeat("a", 2<<20) + `","pairs":[]}`

	// Declared length: refused without reading a byte.
	cr := &countingReader{r: strings.NewReader(big)}
	req := httptest.NewRequest(http.MethodPost, "/v1/enrich", cr)
	req.Header.Set("Content-Type", "application/json")
	req.ContentLength = int64(len(big))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge || errorOf(t, rec).Code != "too_large" || cr.n != 0 {
		t.Errorf("declared 2 MiB: %d %s, %d bytes read", rec.Code, rec.Body.String(), cr.n)
	}

	// No declared length (chunked): stopped just over the cap.
	cr = &countingReader{r: bytes.NewBufferString(big)}
	req = httptest.NewRequest(http.MethodPost, "/v1/enrich", cr)
	req.Header.Set("Content-Type", "application/json")
	req.ContentLength = -1
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge || errorOf(t, rec).Code != "too_large" || cr.n > maxEnrichBody+1 {
		t.Errorf("chunked 2 MiB: %d %s, %d bytes read", rec.Code, rec.Body.String(), cr.n)
	}
}

func TestParseEnrichStopsAtCap(t *testing.T) {
	testutil.NoLeaks(t)
	req, err := parseEnrich(strings.NewReader(pairsBody(20_000, goodPair)))
	if !errors.Is(err, errTooManyPairs) || len(req.Pairs) != maxEnrichPairs {
		t.Fatalf("err = %v with %d pairs decoded", err, len(req.Pairs))
	}
}

func TestEnrichDeadline(t *testing.T) {
	testutil.NoLeaks(t)
	cfg := testCfg(t)
	cfg.RequestTimeout = time.Millisecond
	h := testHandler(t, cfg, slowLookup(10*time.Microsecond))
	rec := post(h, "/v1/enrich", "application/json", strings.NewReader(pairsBody(10_000, goodPair)))
	if rec.Code != http.StatusServiceUnavailable || errorOf(t, rec).Code != "timeout" {
		t.Errorf("%d %.200s, want 503 timeout", rec.Code, rec.Body.String())
	}
}

// A client that goes away stops the workers: the handler returns, writes
// nothing, logs 499 and leaves no goroutine (NoLeaks).
//
// Nothing here depends on speed: every lookup waits until the server has seen
// the disconnect and the cancel has reached the workers' contexts. A worker
// looks at its context every enrichStride pairs, so from then on each can
// finish at most the stride it is in.
func TestEnrichClientCancel(t *testing.T) {
	testutil.NoLeaks(t)
	const workers = 2 // of 5,000 pairs each
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(workers))

	var logs syncBuffer
	var calls atomic.Int64
	var once sync.Once
	first := make(chan struct{})     // closed by the first lookup
	cancelled := make(chan struct{}) // closed when the workers' contexts are cancelled
	holder := &serve.Holder{}
	holder.Store(buildTestIndex(t))
	cfg := testCfg(t)
	cfg.RequestTimeout = time.Minute
	h := NewHandler(cfg, jsonLogger(&logs), holder, fstest.MapFS{}, withLookup(func(ix *index.Index) lookupFunc {
		return func(ip netip.Addr, t int64) (index.Result, error) {
			calls.Add(1)
			once.Do(func() { close(first) })
			<-cancelled
			return ix.Lookup(ip, t)
		}
	}))

	returned := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(returned)
		// The handler gets a context cancelled by hand when the server
		// cancels the request's: cancel returns only once every context
		// derived from it is cancelled, the workers' included.
		ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
		var watch sync.WaitGroup
		watch.Go(func() {
			<-r.Context().Done()
			cancel()
			close(cancelled)
		})
		h.ServeHTTP(w, r.WithContext(ctx))
		watch.Wait()
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/enrich", strings.NewReader(pairsBody(10_000, goodPair)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")

	var wg sync.WaitGroup
	wg.Go(func() {
		<-first // a worker is running
		cancel()
	})
	resp, err := srv.Client().Do(req)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("request succeeded with %d, want it cancelled", resp.StatusCode)
	}
	wg.Wait()
	<-returned

	if n := calls.Load(); n < 1 || n > workers*enrichStride {
		t.Errorf("%d lookups ran, want 1 to %d (one stride per worker) of 10,000", n, workers*enrichStride)
	}
	if line := logs.requestLine(t, "/v1/enrich"); line["status"] != float64(499) {
		t.Errorf("logged status %v, want 499", line["status"])
	}
}

// A request already cancelled gets no body at all.
func TestEnrichCancelledWritesNothing(t *testing.T) {
	testutil.NoLeaks(t)
	h := testHandler(t, testCfg(t))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/v1/enrich", strings.NewReader(pairsBody(5, goodPair))).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Body.Len() != 0 {
		t.Errorf("wrote %q to a cancelled request", rec.Body.String())
	}
}

func FuzzEnrichRequest(f *testing.F) {
	for _, seed := range []string{
		pairsBody(2, goodPair),
		`{"pairs":[{"ip":"::ffff:10.1.2.3","t":"2023-11-14T22:15:00Z"}]}`,
		`{"pairs":[{"ip":"2001:db8::1%eth0","t":-9223372036854775808}]}`,
		`{"pairs":[null,{},{"ip":1}]}`,
		`{"dataset":null,"pairs":[]}`,
		`{"pairs":[{"ip":"8.8.8.8","t":1e99}]}`,
		`{"pairs":[],"x":{}}`,
		`{"pairs":[[[[[[`,
		``,
	} {
		f.Add([]byte(seed))
	}
	ix := buildTestIndex(f)
	f.Fuzz(func(t *testing.T, data []byte) {
		req, err := parseEnrich(bytes.NewReader(data))
		if len(req.Pairs) > maxEnrichPairs {
			t.Fatalf("%d pairs decoded, cap %d", len(req.Pairs), maxEnrichPairs)
		}
		if err != nil {
			return
		}
		if !json.Valid(data) {
			t.Fatalf("accepted invalid JSON %q", data)
		}
		qs, status, bad := enrichQueries(ix, req.Pairs)
		if bad != nil {
			if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
				t.Fatalf("status %d for %+v", status, bad)
			}
			return
		}
		for _, q := range qs {
			if _, err := ix.Lookup(q.ip, q.t); err != nil || !q.ip.Is4() {
				t.Fatalf("accepted pair %v: %v", q, err)
			}
		}
	})
}
