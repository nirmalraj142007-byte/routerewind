package store

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// runCASAndStoreContract tests the Store contract (create, read, range read,
// CAS writes, concurrent race, delete, list) against any Store implementation.
func runCASAndStoreContract(t *testing.T, st Store) {
	t.Helper()
	ctx := t.Context()

	// Missing object returns ErrNotFound.
	if _, err := st.Attrs(ctx, "missing.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Attrs(missing) = %v, want ErrNotFound", err)
	}
	if _, _, err := st.Read(ctx, "missing.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Read(missing) = %v, want ErrNotFound", err)
	}
	if _, _, err := st.ReaderAt(ctx, "missing.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReaderAt(missing) = %v, want ErrNotFound", err)
	}
	if err := st.Delete(ctx, "missing.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete(missing) = %v, want ErrNotFound", err)
	}

	// Create succeeds, second Create fails with ErrExists.
	payload := []byte("0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ")
	attrs, err := st.Create(ctx, "segments/local/test.bin", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if attrs.Size != int64(len(payload)) || attrs.Generation <= 0 {
		t.Fatalf("Create attrs = %+v, want size %d and gen > 0", attrs, len(payload))
	}
	if _, err := st.Create(ctx, "segments/local/test.bin", bytes.NewReader([]byte("other"))); !errors.Is(err, ErrExists) {
		t.Fatalf("second Create = %v, want ErrExists", err)
	}

	// Attrs and Read match.
	gotAttrs, err := st.Attrs(ctx, "segments/local/test.bin")
	if err != nil || gotAttrs != attrs {
		t.Fatalf("Attrs = %+v, %v; want %+v", gotAttrs, err, attrs)
	}
	gotBytes, readAttrs, err := st.Read(ctx, "segments/local/test.bin")
	if err != nil || !bytes.Equal(gotBytes, payload) || readAttrs != attrs {
		t.Fatalf("Read = %q, %+v, %v", gotBytes, readAttrs, err)
	}

	// ReaderAt reads arbitrary ranges, including past-EOF partial read and EOF.
	ra, raAttrs, err := st.ReaderAt(ctx, "segments/local/test.bin")
	if err != nil {
		t.Fatalf("ReaderAt: %v", err)
	}
	defer func() { _ = ra.Close() }()
	if raAttrs != attrs {
		t.Fatalf("ReaderAt attrs = %+v, want %+v", raAttrs, attrs)
	}
	for _, tc := range []struct {
		off, length int
	}{
		{0, 5},
		{10, 12},
		{len(payload) - 4, 4},
		{0, len(payload)},
	} {
		buf := make([]byte, tc.length)
		n, err := ra.ReadAt(buf, int64(tc.off))
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatalf("ReadAt(%d, %d): %v", tc.off, tc.length, err)
		}
		if n != tc.length || !bytes.Equal(buf, payload[tc.off:tc.off+tc.length]) {
			t.Fatalf("ReadAt(%d, %d) = %d, %q; want %q", tc.off, tc.length, n, buf, payload[tc.off:tc.off+tc.length])
		}
	}
	// Reading past EOF returns partial bytes + io.EOF.
	tail := make([]byte, 10)
	n, err := ra.ReadAt(tail, int64(len(payload)-3))
	if !errors.Is(err, io.EOF) || n != 3 || !bytes.Equal(tail[:3], payload[len(payload)-3:]) {
		t.Fatalf("ReadAt tail = %d, %v, %q", n, err, tail[:n])
	}
	if n, err := ra.ReadAt(tail, int64(len(payload))); !errors.Is(err, io.EOF) || n != 0 {
		t.Fatalf("ReadAt at EOF = %d, %v", n, err)
	}

	// WriteIfGeneration(0) creates a new object, fails with ErrPrecondition if it exists.
	m1, err := st.WriteIfGeneration(ctx, "manifest.json", 0, []byte(`{"gen":1}`))
	if err != nil {
		t.Fatalf("WriteIfGeneration(0): %v", err)
	}
	if m1.Generation <= 0 {
		t.Fatalf("WriteIfGeneration(0) gen = %d", m1.Generation)
	}
	if _, err := st.WriteIfGeneration(ctx, "manifest.json", 0, []byte(`{"gen":99}`)); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("WriteIfGeneration(0) on existing = %v, want ErrPrecondition", err)
	}

	// WriteIfGeneration with matching gen succeeds and bumps generation; stale gen fails.
	m2, err := st.WriteIfGeneration(ctx, "manifest.json", m1.Generation, []byte(`{"gen":2}`))
	if err != nil {
		t.Fatalf("WriteIfGeneration(%d): %v", m1.Generation, err)
	}
	if m2.Generation == m1.Generation {
		t.Fatalf("generation did not change: %d", m2.Generation)
	}
	if _, err := st.WriteIfGeneration(ctx, "manifest.json", m1.Generation, []byte(`{"gen":3}`)); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("WriteIfGeneration(stale %d) = %v, want ErrPrecondition", m1.Generation, err)
	}

	// Verify content is still gen 2.
	curData, curAttrs, err := st.Read(ctx, "manifest.json")
	if err != nil || string(curData) != `{"gen":2}` || curAttrs.Generation != m2.Generation {
		t.Fatalf("after stale write: %q, %+v, %v", curData, curAttrs, err)
	}

	// N>=8 goroutines racing WriteIfGeneration from the same generation: exactly one wins.
	const racers = 10
	for round := range 5 {
		cur, err := st.Attrs(ctx, "manifest.json")
		if err != nil {
			t.Fatalf("Attrs round %d: %v", round, err)
		}
		var (
			wg     sync.WaitGroup
			wins   atomic.Int32
			precon atomic.Int32
			start  = make(chan struct{})
		)
		for g := range racers {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				<-start
				body := fmt.Appendf(nil, `{"round":%d,"worker":%d}`, round, worker)
				_, werr := st.WriteIfGeneration(ctx, "manifest.json", cur.Generation, body)
				switch {
				case werr == nil:
					wins.Add(1)
				case errors.Is(werr, ErrPrecondition):
					precon.Add(1)
				default:
					t.Errorf("round %d worker %d unexpected err: %v", round, worker, werr)
				}
			}(g)
		}
		close(start)
		wg.Wait()
		if wins.Load() != 1 || precon.Load() != racers-1 {
			t.Fatalf("round %d race: wins=%d, ErrPrecondition=%d, want 1 and %d", round, wins.Load(), precon.Load(), racers-1)
		}
	}

	// List filters by prefix and excludes sidecars/locks.
	all, err := st.List(ctx, "")
	if err != nil {
		t.Fatalf("List(''): %v", err)
	}
	wantAll := []string{"manifest.json", "segments/local/test.bin"}
	if !slices.Equal(all, wantAll) {
		t.Fatalf("List('') = %v, want %v", all, wantAll)
	}
	segs, err := st.List(ctx, "segments/")
	if err != nil {
		t.Fatalf("List('segments/'): %v", err)
	}
	if !slices.Equal(segs, []string{"segments/local/test.bin"}) {
		t.Fatalf("List('segments/') = %v", segs)
	}

	// Delete removes the object.
	if err := st.Delete(ctx, "manifest.json"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := st.Attrs(ctx, "manifest.json"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Attrs after Delete = %v, want ErrNotFound", err)
	}
}

func TestDirStore(t *testing.T) {
	d, err := NewDir(t.TempDir())
	if err != nil {
		t.Fatalf("NewDir: %v", err)
	}
	runCASAndStoreContract(t, d)
}

func TestDirExternalFileWithoutGenSidecar(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "segments", "local", "sample.rrwd")
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	d, err := NewDir(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	attrs, err := d.Attrs(ctx, "segments/local/sample.rrwd")
	if err != nil {
		t.Fatalf("Attrs: %v", err)
	}
	if attrs.Size != 5 || attrs.Generation != 1 {
		t.Fatalf("attrs = %+v, want size=5 gen=1", attrs)
	}
	// WriteIfGeneration(0) sees existing file (gen 1) -> ErrPrecondition.
	if _, err := d.WriteIfGeneration(ctx, "segments/local/sample.rrwd", 0, []byte("x")); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("WriteIfGeneration(0) = %v, want ErrPrecondition", err)
	}
	// WriteIfGeneration(1) succeeds and creates .gen=2.
	next, err := d.WriteIfGeneration(ctx, "segments/local/sample.rrwd", 1, []byte("updated"))
	if err != nil || next.Generation != 2 {
		t.Fatalf("WriteIfGeneration(1) = %+v, %v", next, err)
	}
}

func TestDirInvalidNames(t *testing.T) {
	d, err := NewDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for _, bad := range []string{"", "/", "/abs", "a//b", "../escape", "a/../b", "a/./b", "a\\b", "foo/", "a.gen", "a.lock"} {
		if _, err := d.Attrs(ctx, bad); err == nil {
			t.Errorf("Attrs(%q) succeeded, want error", bad)
		}
		if _, err := d.Create(ctx, bad, strings.NewReader("x")); err == nil {
			t.Errorf("Create(%q) succeeded, want error", bad)
		}
	}
}
