package store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const tornName = "test/manifest.json"

// tornBody is what these tests write as generation gen: gen bytes, so that
// the size alone tells which generation a content belongs to.
func tornBody(gen int64) []byte { return bytes.Repeat([]byte("x"), int(gen)) }

// dirReads are Dir's three ways to read an object with its number. Each
// returns the size of the content it saw.
var dirReads = map[string]func(context.Context, *Dir) (int64, Attrs, error){
	"Read": func(ctx context.Context, d *Dir) (int64, Attrs, error) {
		b, a, err := d.Read(ctx, tornName)
		return int64(len(b)), a, err
	},
	"Attrs": func(ctx context.Context, d *Dir) (int64, Attrs, error) {
		a, err := d.Attrs(ctx, tornName)
		return a.Size, a, err
	},
	"ReaderAt": func(ctx context.Context, d *Dir) (int64, Attrs, error) {
		ra, a, err := d.ReaderAt(ctx, tornName)
		if err != nil {
			return 0, a, err
		}
		defer func() { _ = ra.Close() }()
		n, err := ra.ReadAt(make([]byte, 64), 0)
		if n == 0 {
			return 0, a, err
		}
		return int64(n), a, nil
	},
}

func newTornDir(t *testing.T) *Dir {
	t.Helper()
	d, err := NewDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.WriteIfGeneration(t.Context(), tornName, 0, tornBody(1)); err != nil {
		t.Fatal(err)
	}
	return d
}

// TestDirReadsWriterBetween forces a whole write between a read's content and
// its number. The read must return a content with its own number: the old
// content with the new number is a CAS token that overwrites the new content.
func TestDirReadsWriterBetween(t *testing.T) {
	for op, read := range dirReads {
		t.Run(op, func(t *testing.T) {
			d := newTornDir(t)
			var once sync.Once
			d.Between = func(when, _ string) {
				if when != "read" {
					return
				}
				once.Do(func() {
					if _, err := d.WriteIfGeneration(t.Context(), tornName, 1, tornBody(2)); err != nil {
						t.Error(err)
					}
				})
			}
			size, a, err := read(t.Context(), d)
			if err != nil {
				t.Fatal(err)
			}
			if size != a.Generation || a.Size != size {
				t.Fatalf("content of generation %d returned as generation %d (attrs size %d)", size, a.Generation, a.Size)
			}
		})
	}
}

// TestDirReadsDuringWrite reads while a writer has put the content in place
// but not its number. The read must wait for the number, not pair the new
// content with the old one.
func TestDirReadsDuringWrite(t *testing.T) {
	for op, read := range dirReads {
		t.Run(op, func(t *testing.T) {
			d := newTornDir(t)
			w := &Dir{root: d.root}
			inGap, finish := make(chan struct{}), make(chan struct{})
			w.Between = func(when, _ string) {
				if when == "write" {
					close(inGap)
					<-finish
				}
			}
			var wg sync.WaitGroup
			wg.Go(func() {
				if _, err := w.WriteIfGeneration(t.Context(), tornName, 1, tornBody(2)); err != nil {
					t.Error(err)
				}
			})
			<-inGap
			var once sync.Once
			release := func() { once.Do(func() { close(finish) }) }
			tries := 0
			d.Between = func(string, string) {
				if tries++; tries == 3 {
					release()
				}
			}
			size, a, err := read(t.Context(), d)
			release()
			wg.Wait()
			if err != nil {
				t.Fatal(err)
			}
			if size != 2 || a != (Attrs{Size: 2, Generation: 2}) {
				t.Fatalf("content of generation %d returned as %+v", size, a)
			}
		})
	}
}

const crashEnv = "RR_TEST_DIR_CRASH"

// TestDirCrashChild is not a test: it is the process TestDirCrashMidWrite
// starts to die between a write's two files, with no deferred call run.
func TestDirCrashChild(t *testing.T) {
	root := os.Getenv(crashEnv)
	if root == "" {
		t.Skip("only as a child of TestDirCrashMidWrite")
	}
	d := &Dir{root: root, Between: func(op, _ string) {
		if op == "write" {
			os.Exit(3)
		}
	}}
	_, err := d.WriteIfGeneration(t.Context(), tornName, 1, tornBody(2))
	t.Fatalf("still alive: %v", err)
}

// checkIncomplete checks that all three reads, and a write, fail within the
// limit. The clock is synctest's, so the limit costs no real time.
func checkIncomplete(t *testing.T, root string) {
	t.Helper()
	for op, read := range dirReads {
		t.Run(op, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := &Dir{root: root}
				began := time.Now()
				size, a, err := read(t.Context(), d)
				if !errors.Is(err, ErrIncomplete) {
					t.Fatalf("read content of generation %d as %+v, %v; want ErrIncomplete", size, a, err)
				}
				if took := time.Since(began); took > dirLockTimeout+dirLockBackoff {
					t.Fatalf("gave up after %v, limit %v", took, dirLockTimeout)
				}
				if !strings.Contains(err.Error(), ".lock") {
					t.Errorf("the error does not name the lock file: %v", err)
				}
				// A caller that gives up earlier is not held to the limit.
				ctx, cancel := context.WithTimeout(t.Context(), 10*dirLockBackoff)
				defer cancel()
				if _, _, err := read(ctx, d); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrIncomplete) {
					t.Fatalf("with an expiring context: %v", err)
				}
			})
		})
	}
	synctest.Test(t, func(t *testing.T) {
		d := &Dir{root: root}
		for gen := range int64(3) {
			if _, err := d.WriteIfGeneration(t.Context(), tornName, gen, tornBody(3)); err == nil {
				t.Fatalf("a write at %d went through a lock it does not hold", gen)
			}
		}
	})
}

// TestDirCrashMidWrite kills a writer between the content and its number. The
// files then hold generation 2's content and number 1; no read may return
// them, and the repair docs/design.md gives makes the object usable again
// without letting a writer from before the crash through.
func TestDirCrashMidWrite(t *testing.T) {
	d := newTornDir(t)
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDirCrashChild$") //nolint:gosec // this test binary
	cmd.Env = append(os.Environ(), crashEnv+"="+d.root)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("child: %v\n%s", err, out)
	}
	obj := filepath.Join(d.root, filepath.FromSlash(tornName))
	content, cerr := os.ReadFile(obj) //nolint:gosec // under the test's directory
	number, nerr := readGenFile(obj + ".gen")
	if cerr != nil || nerr != nil || len(content) != 2 || number != 1 {
		t.Fatalf("after the crash: content of generation %d, number %d; %v, %v", len(content), number, cerr, nerr)
	}
	checkIncomplete(t, d.root)

	// The repair: raise the number by one, then remove the lock.
	if err := os.WriteFile(obj+".gen", strconv.AppendInt(nil, number+1, 10), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(obj + ".lock"); err != nil {
		t.Fatal(err)
	}
	for op, read := range dirReads {
		if size, a, err := read(t.Context(), d); err != nil || size != 2 || a.Generation != 2 {
			t.Fatalf("%s after the repair: generation %d as %+v, %v", op, size, a, err)
		}
	}
	if _, err := d.WriteIfGeneration(t.Context(), tornName, 1, tornBody(3)); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("write at the number read before the crash: %v", err)
	}
}

// TestDirLeftoverLock: a lock whose writer is gone, over a content and number
// that do match. Reads cannot know that they do, so they fail too, in time.
func TestDirLeftoverLock(t *testing.T) {
	d := newTornDir(t)
	lock := filepath.Join(d.root, filepath.FromSlash(tornName)) + ".lock"
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	checkIncomplete(t, d.root)
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	for op, read := range dirReads {
		if size, a, err := read(t.Context(), d); err != nil || size != 1 || a.Generation != 1 {
			t.Fatalf("%s without the lock: generation %d as %+v, %v", op, size, a, err)
		}
	}
}

// TestDirNumberWriteFails: the content is replaced, then writing its number
// fails (a full disk). The writer must not unlock the pair it left unmatched.
func TestDirNumberWriteFails(t *testing.T) {
	d := newTornDir(t)
	gen := filepath.Join(d.root, filepath.FromSlash(tornName)) + ".gen"
	d.Between = func(op, _ string) {
		if op != "write" {
			return
		}
		// A directory in the number's place makes its rename fail.
		if err := errors.Join(os.Rename(gen, gen+".aside"), os.Mkdir(gen, 0o750)); err != nil {
			t.Error(err)
		}
	}
	if _, err := d.WriteIfGeneration(t.Context(), tornName, 1, tornBody(2)); err == nil {
		t.Fatal("write succeeded without its number")
	}
	if err := errors.Join(os.Remove(gen), os.Rename(gen+".aside", gen)); err != nil {
		t.Fatal(err)
	}
	checkIncomplete(t, d.root)
}
