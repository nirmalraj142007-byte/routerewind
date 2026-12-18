package fetch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testLog(t *testing.T) *slog.Logger {
	return slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func body(name string) []byte {
	return bytes.Repeat([]byte("mrt bytes of "+name+"\n"), 100)
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// archive is a test server serving body(name) at /<name> for every name
// registered with entry; other paths are 404. A path can be
// given a script of statuses (one per request; the last repeats), where 0
// means "serve the body" and -1 means "drop the connection mid-body".
type archive struct {
	t       *testing.T
	srv     *httptest.Server
	mu      sync.Mutex
	files   map[string][]byte
	scripts map[string][]int
	hits    map[string]int
	uas     []string
}

func newArchive(t *testing.T) *archive {
	a := &archive{t: t, files: map[string][]byte{}, scripts: map[string][]int{}, hits: map[string]int{}}
	a.srv = httptest.NewServer(http.HandlerFunc(a.serve))
	t.Cleanup(a.srv.Close)
	return a
}

func (a *archive) serve(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	a.mu.Lock()
	n := a.hits[name]
	a.hits[name]++
	a.uas = append(a.uas, r.Header.Get("User-Agent"))
	script := a.scripts[name]
	content, known := a.files[name]
	a.mu.Unlock()
	if !known {
		http.NotFound(w, r)
		return
	}

	status := 0
	if len(script) > 0 {
		status = script[min(n, len(script)-1)]
	}
	switch status {
	case 0:
		_, _ = w.Write(content)
	case -1:
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		_, _ = w.Write(content[:10])
		w.(http.Flusher).Flush()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	default:
		http.Error(w, http.StatusText(status), status)
	}
}

func (a *archive) entry(name string) Entry {
	a.mu.Lock()
	a.files[name] = body(name)
	a.mu.Unlock()
	return Entry{URL: a.srv.URL + "/" + name, Path: "rv/" + name}
}

func (a *archive) hitCount(name string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hits[name]
}

// readUnder reads rel inside dir through an os.Root, so the test cannot
// read outside the directory it created.
func readUnder(dir, rel string) ([]byte, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	return r.ReadFile(rel)
}

// leftovers lists every *.part file under root.
func leftovers(t *testing.T, root string) []string {
	t.Helper()
	var parts []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasSuffix(p, ".part") {
			parts = append(parts, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return parts
}

func TestFetchRecordsChecksumsAndSkipsExisting(t *testing.T) {
	a := newArchive(t)
	root := t.TempDir()
	names := []string{"a.bz2", "b.bz2", "c.bz2"}
	var entries []Entry
	for _, n := range names {
		entries = append(entries, a.entry(n))
	}

	got, stats, err := FetchWithStats(t.Context(), a.srv.Client(), entries, root, 2, Record, testLog(t))
	if err != nil {
		t.Fatal(err)
	}
	for i, e := range got {
		want := body(names[i])
		if e.SHA256 != sha(want) || e.Bytes != int64(len(want)) {
			t.Errorf("%s: sha %s bytes %d, want %s %d", e.Path, e.SHA256, e.Bytes, sha(want), len(want))
		}
		onDisk, err := readUnder(root, filepath.FromSlash(e.Path))
		if err != nil || !bytes.Equal(onDisk, want) {
			t.Errorf("%s on disk: err %v, equal %v", e.Path, err, bytes.Equal(onDisk, want))
		}
	}
	if stats.Downloaded != 3 || stats.Skipped != 0 {
		t.Errorf("first run stats %+v", stats)
	}
	if p := leftovers(t, root); len(p) != 0 {
		t.Errorf("leftover .part files: %v", p)
	}
	for _, ua := range a.uas {
		if ua != UserAgent {
			t.Errorf("User-Agent %q, want %q", ua, UserAgent)
		}
	}

	// Second run, no checksums given: files on disk are hashed, not fetched.
	again, stats, err := FetchWithStats(t.Context(), a.srv.Client(), entries, root, 2, Record, testLog(t))
	if err != nil {
		t.Fatal(err)
	}
	if stats.Skipped != 3 || stats.Downloaded != 0 {
		t.Errorf("second run stats %+v", stats)
	}
	for i := range again {
		if again[i] != got[i] {
			t.Errorf("second run entry %+v, want %+v", again[i], got[i])
		}
	}
	for _, n := range names {
		if h := a.hitCount(n); h != 1 {
			t.Errorf("%s fetched %d times, want 1", n, h)
		}
	}
}

func TestFetchRetries(t *testing.T) {
	tests := []struct {
		name     string
		script   []int
		wantHits int
		wantErr  error // nil = success
	}{
		{"503,503,200 succeeds on the third attempt", []int{503, 503, 0}, 3, nil},
		{"503 x3 fails", []int{503, 503, 503}, 3, ErrStatus},
		{"429 then 200", []int{429, 0}, 2, nil},
		{"connection dropped mid-body then 200", []int{-1, 0}, 2, nil},
		{"404 is not retried", []int{404}, 1, ErrMissing},
		{"400 is not retried", []int{400}, 1, ErrStatus},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newArchive(t)
			a.scripts["f.bz2"] = tt.script
			root := t.TempDir()
			got, err := Fetch(t.Context(), a.srv.Client(), []Entry{a.entry("f.bz2")}, root, 1, Record, testLog(t))
			if h := a.hitCount("f.bz2"); h != tt.wantHits {
				t.Errorf("hits %d, want %d", h, tt.wantHits)
			}
			final := filepath.Join(root, "rv", "f.bz2")
			if tt.wantErr == nil {
				if err != nil {
					t.Fatal(err)
				}
				if got[0].SHA256 != sha(body("f.bz2")) {
					t.Errorf("sha %s", got[0].SHA256)
				}
				return
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if _, statErr := os.Stat(final); !errors.Is(statErr, fs.ErrNotExist) {
				t.Errorf("final file exists after failure: %v", statErr)
			}
			if got[0].SHA256 != "" {
				t.Errorf("failed entry has sha %s", got[0].SHA256)
			}
			if p := leftovers(t, root); len(p) != 0 {
				t.Errorf("leftover .part files: %v", p)
			}
		})
	}
}

func TestFetchMissingDoesNotStopOthers(t *testing.T) {
	a := newArchive(t)
	a.scripts["gone.bz2"] = []int{404}
	entries := []Entry{a.entry("a.bz2"), a.entry("gone.bz2"), a.entry("b.bz2")}
	got, stats, err := FetchWithStats(t.Context(), a.srv.Client(), entries, t.TempDir(), 1, Record, testLog(t))
	if !errors.Is(err, ErrMissing) {
		t.Fatalf("err = %v, want ErrMissing", err)
	}
	if !strings.Contains(err.Error(), "gone.bz2") {
		t.Errorf("error does not name the missing file: %v", err)
	}
	if got[0].SHA256 == "" || got[2].SHA256 == "" || got[1].SHA256 != "" {
		t.Errorf("entries %+v", got)
	}
	if stats.Downloaded != 2 || stats.Missing != 1 || stats.Failed != 0 {
		t.Errorf("stats %+v", stats)
	}
}

func TestFetchChecksums(t *testing.T) {
	good := sha(body("f.bz2"))
	bad := sha([]byte("something else"))
	tests := []struct {
		name     string
		mode     Mode
		local    []byte // nil = no local file
		lockSHA  string
		wantErr  error
		wantHits int
	}{
		{"verify: matching local file is not downloaded", Verify, body("f.bz2"), good, nil, 0},
		{"verify: tampered local file", Verify, []byte("tampered"), good, ErrChecksum, 0},
		{"verify: missing local file is downloaded and checked", Verify, nil, good, nil, 1},
		{"verify: upstream differs from lock", Verify, nil, bad, ErrChecksum, 1},
		{"verify: entry without checksum", Verify, body("f.bz2"), "", ErrNoChecksum, 0},
		{"record: corrupt local file is downloaded again", Record, []byte("tampered"), good, nil, 1},
		{"record: upstream differs from lock", Record, nil, bad, ErrChecksum, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newArchive(t)
			root := t.TempDir()
			final := filepath.Join(root, "rv", "f.bz2")
			if tt.local != nil {
				if err := os.MkdirAll(filepath.Dir(final), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(final, tt.local, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			e := a.entry("f.bz2")
			e.SHA256 = tt.lockSHA
			_, err := Fetch(t.Context(), a.srv.Client(), []Entry{e}, root, 1, tt.mode, testLog(t))
			if !errors.Is(err, tt.wantErr) || (tt.wantErr == nil && err != nil) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if h := a.hitCount("f.bz2"); h != tt.wantHits {
				t.Errorf("hits %d, want %d", h, tt.wantHits)
			}
			onDisk, _ := readUnder(root, filepath.Join("rv", "f.bz2"))
			switch {
			case tt.wantErr == nil && !bytes.Equal(onDisk, body("f.bz2")):
				t.Errorf("file on disk is not the upstream body")
			case tt.wantErr != nil && tt.local != nil && !bytes.Equal(onDisk, tt.local):
				t.Errorf("local file was modified on failure")
			case tt.wantErr != nil && tt.local == nil && onDisk != nil:
				t.Errorf("mismatching download was renamed into place")
			}
			if p := leftovers(t, root); len(p) != 0 {
				t.Errorf("leftover .part files: %v", p)
			}
		})
	}
}

func TestFetchParallelLimit(t *testing.T) {
	const parallel = 3
	var cur, peak atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := cur.Add(1)
		defer cur.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		_, _ = w.Write([]byte("mrt bytes"))
	}))
	defer srv.Close()

	var entries []Entry
	for i := range 16 {
		name := fmt.Sprintf("f%02d.bz2", i)
		entries = append(entries, Entry{URL: srv.URL + "/" + name, Path: name})
	}
	if _, err := Fetch(t.Context(), srv.Client(), entries, t.TempDir(), parallel, Record, testLog(t)); err != nil {
		t.Fatal(err)
	}
	if p := peak.Load(); p > parallel || p < 2 {
		t.Errorf("peak concurrent requests %d, want between 2 and %d", p, parallel)
	} else {
		t.Logf("peak concurrent requests %d (limit %d)", p, parallel)
	}
}

func TestFetchCancelStopsPromptly(t *testing.T) {
	started := make(chan struct{}, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000000")
		_, _ = w.Write(make([]byte, 1024))
		w.(http.Flusher).Flush()
		started <- struct{}{}
		<-r.Context().Done() // stall until the client goes away
	}))
	defer srv.Close()

	root := t.TempDir()
	var entries []Entry
	for i := range 4 {
		name := fmt.Sprintf("slow%d.bz2", i)
		entries = append(entries, Entry{URL: srv.URL + "/" + name, Path: "rv/" + name})
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := Fetch(ctx, srv.Client(), entries, root, 2, Record, testLog(t))
		done <- err
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Fetch did not stop within 5 s of cancellation")
	}
	for _, e := range entries {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(e.Path))); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s renamed into place after cancel (stat err %v)", e.Path, err)
		}
	}
	if p := leftovers(t, root); len(p) != 0 {
		t.Errorf("leftover .part files: %v", p)
	}
}

func TestFetchPerFileTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(300 * time.Millisecond): // a slow archive
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte("mrt bytes"))
	}))
	defer srv.Close()
	entries := []Entry{{URL: srv.URL + "/slow.bz2", Path: "rv/slow.bz2"}}

	root := t.TempDir()
	_, _, err := FetchWithTimeout(t.Context(), srv.Client(), entries, root, 1, Record, 50*time.Millisecond, testLog(t))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("50 ms limit: err = %v, want context.DeadlineExceeded", err)
	}
	if p := leftovers(t, root); len(p) != 0 {
		t.Errorf("leftover .part files: %v", p)
	}
	got, st, err := FetchWithTimeout(t.Context(), srv.Client(), entries, root, 1, Record, 5*time.Second, testLog(t))
	if err != nil || st.Downloaded != 1 || got[0].Bytes != int64(len("mrt bytes")) {
		t.Fatalf("5 s limit: err %v, stats %+v, entry %+v", err, st, got[0])
	}
}

func TestFetchRejectsBadEntries(t *testing.T) {
	tests := []struct {
		name    string
		entries []Entry
	}{
		{"parent escape", []Entry{{URL: "http://x/a", Path: "../a"}}},
		{"absolute path", []Entry{{URL: "http://x/a", Path: "/etc/a"}}},
		{"empty path", []Entry{{URL: "http://x/a", Path: ""}}},
		{"empty URL", []Entry{{Path: "a"}}},
		{"duplicate", []Entry{{URL: "http://x/a", Path: "a"}, {URL: "http://x/b", Path: "a"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Fetch(t.Context(), http.DefaultClient, tt.entries, t.TempDir(), 1, Record, nil)
			if !errors.Is(err, ErrBadEntry) {
				t.Errorf("err = %v, want ErrBadEntry", err)
			}
		})
	}
}

func TestBackoffFullJitter(t *testing.T) {
	r := newRetrier(slog.New(slog.DiscardHandler))
	tests := []struct {
		n    int
		ceil time.Duration
	}{
		{0, 500 * time.Millisecond},
		{1, time.Second},
		{2, 2 * time.Second},
		{3, 4 * time.Second},
		{4, 8 * time.Second},
		{5, 8 * time.Second}, // capped
		{62, 8 * time.Second},
		{1000, 8 * time.Second},
	}
	for _, tt := range tests {
		var maxSeen time.Duration
		for range 2000 {
			d := r.backoff(tt.n)
			if d < 0 || d >= tt.ceil {
				t.Fatalf("backoff(%d) = %v, want in [0, %v)", tt.n, d, tt.ceil)
			}
			maxSeen = max(maxSeen, d)
		}
		if maxSeen < tt.ceil/2 {
			t.Errorf("backoff(%d): max of 2000 samples %v, want spread up to %v", tt.n, maxSeen, tt.ceil)
		}
	}
}

func TestRetryHonoursContextDuringBackoff(t *testing.T) {
	r := retrier{log: slog.New(slog.DiscardHandler), attempts: 3, base: time.Hour, cap: time.Hour}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := r.retry(ctx, "x", func(context.Context) error { return retryable(errors.New("boom")) })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want DeadlineExceeded", err)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("retry took %v after the deadline", el)
	}
}

func TestParseMode(t *testing.T) {
	for _, m := range []Mode{Record, Verify} {
		got, err := ParseMode(m.String())
		if err != nil || got != m {
			t.Errorf("ParseMode(%q) = %v, %v", m.String(), got, err)
		}
	}
	if _, err := ParseMode("bogus"); err == nil {
		t.Error("ParseMode(bogus) succeeded")
	}
}
