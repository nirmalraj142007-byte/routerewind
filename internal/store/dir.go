package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	dirLockTimeout = 2 * time.Second
	dirLockBackoff = 2 * time.Millisecond
)

// ErrIncomplete is returned (wrapped) by Dir's reads when an object's content
// and number stay in doubt for dirLockTimeout: its lock file is there all that
// time. Unless a writer is really that slow, one crashed and left the lock.
var ErrIncomplete = errors.New("store: object may be half written")

// Dir is a local-filesystem Store rooted at a directory. Object generations
// are stored in <name>.gen sidecar files, and Create/WriteIfGeneration
// serialize per-object via exclusive <name>.lock files. Reads take no lock:
// see settled.
type Dir struct {
	root string

	// Between, when set, is called between an object's two files: by reads
	// (op "read") after the content and before its number, by writes (op
	// "write") after the content is in place and before its number is. Tests
	// use it to force another writer, or a crash, into that gap. Set it before
	// the Dir is used.
	Between func(op, name string)
}

func (d *Dir) between(op, name string) {
	if d.Between != nil {
		d.Between(op, name)
	}
}

// NewDir returns a Dir store rooted at root.
func NewDir(root string) (*Dir, error) {
	if root == "" {
		return nil, errors.New("store: dir root must not be empty")
	}
	return &Dir{root: filepath.Clean(root)}, nil
}

func (d *Dir) paths(name string) (objPath, genPath, lockPath string, err error) {
	clean, err := cleanName(name)
	if err != nil {
		return "", "", "", err
	}
	obj := filepath.Join(d.root, filepath.FromSlash(clean))
	return obj, obj + ".gen", obj + ".lock", nil
}

// settled runs read, which reads the content of name, until that content is
// known to belong to the number returned with it, and returns that number.
// The number and the content are two files, so a writer can change both while
// a reader is between them. Writers replace the content first, then the
// number, then remove the lock. So once the content is read,
//   - no lock means that the writer of this content has written its number,
//   - and the same number as before the content means that no writer finished
//     in between.
//
// Otherwise it tries again, for dirLockTimeout, then fails with ErrIncomplete:
// a writer that crashed leaves its lock, and what it wrote is in doubt.
// Readers take no lock themselves, so they never hold up a writer and work on
// a read-only directory.
func (d *Dir) settled(ctx context.Context, name string, read func(objPath string) error) (int64, error) {
	objPath, genPath, lockPath, err := d.paths(name)
	if err != nil {
		return 0, err
	}
	deadline := time.Now().Add(dirLockTimeout)
	for {
		before, err := readGenFile(genPath)
		if err != nil {
			return 0, err
		}
		if err := read(objPath); err != nil {
			return 0, err
		}
		d.between("read", name)
		_, lockErr := os.Stat(lockPath)
		if lockErr != nil && !errors.Is(lockErr, os.ErrNotExist) {
			return 0, lockErr
		}
		after, err := readGenFile(genPath)
		if err != nil {
			return 0, err
		}
		if lockErr != nil && after == before {
			return after, nil
		}
		more, err := waitDir(ctx, deadline)
		if err != nil {
			return 0, err
		}
		if !more {
			return 0, fmt.Errorf("%w: being written for %v, or its writer crashed and left %s (see docs/design.md)",
				ErrIncomplete, dirLockTimeout, lockPath)
		}
	}
}

// Attrs returns the size and generation of name.
func (d *Dir) Attrs(ctx context.Context, name string) (Attrs, error) {
	if err := ctx.Err(); err != nil {
		return Attrs{}, fmt.Errorf("store: attrs %s: %w", name, err)
	}
	var size int64
	gen, err := d.settled(ctx, name, func(objPath string) error {
		fi, err := os.Stat(objPath)
		if err != nil {
			return notFound(err)
		}
		if fi.IsDir() {
			return ErrNotFound
		}
		size = fi.Size()
		return nil
	})
	if err != nil {
		return Attrs{}, fmt.Errorf("store: attrs %s: %w", name, err)
	}
	return Attrs{Size: size, Generation: gen}, nil
}

// ReaderAt opens name for random-access reads.
func (d *Dir) ReaderAt(ctx context.Context, name string) (ReaderAtCloser, Attrs, error) {
	if err := ctx.Err(); err != nil {
		return nil, Attrs{}, fmt.Errorf("store: open %s: %w", name, err)
	}
	// f stays open on the content it was opened on: a later write renames a
	// new file into place.
	var f *os.File
	var size int64
	closeFile := func() {
		if f != nil {
			_ = f.Close() // read-only
			f = nil
		}
	}
	gen, err := d.settled(ctx, name, func(objPath string) error {
		closeFile() // of the try before
		var err error
		if f, err = os.Open(objPath); err != nil { //nolint:gosec // validated under d.root by cleanName
			f = nil
			return notFound(err)
		}
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		if fi.IsDir() {
			return ErrNotFound
		}
		size = fi.Size()
		return nil
	})
	if err != nil {
		closeFile()
		return nil, Attrs{}, fmt.Errorf("store: open %s: %w", name, err)
	}
	return f, Attrs{Size: size, Generation: gen}, nil
}

// Read reads the entire contents of name.
func (d *Dir) Read(ctx context.Context, name string) ([]byte, Attrs, error) {
	if err := ctx.Err(); err != nil {
		return nil, Attrs{}, fmt.Errorf("store: read %s: %w", name, err)
	}
	var data []byte
	gen, err := d.settled(ctx, name, func(objPath string) error {
		var err error
		data, err = os.ReadFile(objPath) //nolint:gosec // validated under d.root by cleanName
		return notFound(err)
	})
	if err != nil {
		return nil, Attrs{}, fmt.Errorf("store: read %s: %w", name, err)
	}
	return data, Attrs{Size: int64(len(data)), Generation: gen}, nil
}

// notFound maps a missing file to ErrNotFound and returns any other err.
func notFound(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return ErrNotFound
	}
	return err
}

// Create writes a new object from r, failing with ErrExists if it already exists.
func (d *Dir) Create(ctx context.Context, name string, r io.Reader) (Attrs, error) {
	if err := ctx.Err(); err != nil {
		return Attrs{}, fmt.Errorf("store: create %s: %w", name, err)
	}
	objPath, genPath, lockPath, err := d.paths(name)
	if err != nil {
		return Attrs{}, err
	}
	if err := os.MkdirAll(filepath.Dir(objPath), 0o755); err != nil { //nolint:gosec // store dir shared with container reader
		return Attrs{}, fmt.Errorf("store: create %s: %w", name, err)
	}
	unlock, err := acquireLock(ctx, name, lockPath)
	if err != nil {
		return Attrs{}, err
	}
	// From the moment the content is in place until its number is, the lock is
	// what tells readers and writers that the two do not match. An error (or a
	// panic) in between leaves it there.
	matched := true
	defer func() {
		if matched {
			unlock()
		}
	}()

	exists, _, err := currentState(objPath, genPath)
	if err != nil {
		return Attrs{}, fmt.Errorf("store: create %s: %w", name, err)
	}
	if exists {
		return Attrs{}, fmt.Errorf("store: create %s: %w", name, ErrExists)
	}

	var written int64
	if err := writeTempAndRename(objPath, func(w io.Writer) error {
		n, copyErr := io.Copy(w, r)
		written = n
		return copyErr
	}); err != nil {
		return Attrs{}, fmt.Errorf("store: create %s: %w", name, err)
	}
	matched = false
	d.between("write", name)
	if err := writeGenFile(genPath, 1); err != nil {
		return Attrs{}, fmt.Errorf("store: create %s: %w", name, err)
	}
	matched = true
	return Attrs{Size: written, Generation: 1}, nil
}

// WriteIfGeneration atomically replaces name when its current generation
// matches gen (gen == 0 requires that the object does not exist).
func (d *Dir) WriteIfGeneration(ctx context.Context, name string, gen int64, data []byte) (Attrs, error) {
	if err := ctx.Err(); err != nil {
		return Attrs{}, fmt.Errorf("store: write %s: %w", name, err)
	}
	if gen < 0 {
		return Attrs{}, fmt.Errorf("store: write %s: negative generation %d: %w", name, gen, ErrPrecondition)
	}
	objPath, genPath, lockPath, err := d.paths(name)
	if err != nil {
		return Attrs{}, err
	}
	if err := os.MkdirAll(filepath.Dir(objPath), 0o755); err != nil { //nolint:gosec // store dir shared with container reader
		return Attrs{}, fmt.Errorf("store: write %s: %w", name, err)
	}
	unlock, err := acquireLock(ctx, name, lockPath)
	if err != nil {
		return Attrs{}, err
	}
	// From the moment the content is in place until its number is, the lock is
	// what tells readers and writers that the two do not match. An error (or a
	// panic) in between leaves it there.
	matched := true
	defer func() {
		if matched {
			unlock()
		}
	}()

	_, curGen, err := currentState(objPath, genPath)
	if err != nil {
		return Attrs{}, fmt.Errorf("store: write %s: %w", name, err)
	}
	if curGen != gen {
		return Attrs{}, fmt.Errorf("store: write %s: generation %d != %d: %w", name, curGen, gen, ErrPrecondition)
	}

	if err := writeTempAndRename(objPath, func(w io.Writer) error {
		_, writeErr := w.Write(data)
		return writeErr
	}); err != nil {
		return Attrs{}, fmt.Errorf("store: write %s: %w", name, err)
	}
	matched = false
	d.between("write", name)
	nextGen := curGen + 1
	if err := writeGenFile(genPath, nextGen); err != nil {
		return Attrs{}, fmt.Errorf("store: write %s: %w", name, err)
	}
	matched = true
	return Attrs{Size: int64(len(data)), Generation: nextGen}, nil
}

// Delete removes name and its generation sidecar.
func (d *Dir) Delete(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("store: delete %s: %w", name, err)
	}
	objPath, genPath, lockPath, err := d.paths(name)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Dir(objPath)); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("store: delete %s: %w", name, ErrNotFound)
	}
	unlock, err := acquireLock(ctx, name, lockPath)
	if err != nil {
		return err
	}
	defer unlock()

	if err := os.Remove(objPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			_ = os.Remove(genPath)
			return fmt.Errorf("store: delete %s: %w", name, ErrNotFound)
		}
		return fmt.Errorf("store: delete %s: %w", name, err)
	}
	if err := os.Remove(genPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("store: delete %s gen: %w", name, err)
	}
	return nil
}

// List returns sorted object names matching prefix.
func (d *Dir) List(ctx context.Context, prefix string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("store: list %q: %w", prefix, err)
	}
	if _, err := os.Stat(d.root); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var names []string
	err := filepath.WalkDir(d.root, func(path string, de fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if de.IsDir() {
			return nil
		}
		base := de.Name()
		if strings.HasSuffix(base, ".gen") || strings.HasSuffix(base, ".lock") || strings.Contains(base, ".tmp-") {
			return nil
		}
		rel, err := filepath.Rel(d.root, path)
		if err != nil {
			return err
		}
		slash := filepath.ToSlash(rel)
		if strings.HasPrefix(slash, prefix) {
			names = append(names, slash)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("store: list %q: %w", prefix, err)
	}
	slices.Sort(names)
	return names, nil
}

func acquireLock(ctx context.Context, name, lockPath string) (func(), error) {
	deadline := time.Now().Add(dirLockTimeout)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // lock path under d.root
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(lockPath) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("store: lock %s: %w", name, err)
		}
		more, err := waitDir(ctx, deadline)
		if err != nil {
			return nil, fmt.Errorf("store: lock %s: %w", name, err)
		}
		if !more {
			return nil, fmt.Errorf("store: lock %s: %w", name, context.DeadlineExceeded)
		}
	}
}

// waitDir sleeps for dirLockBackoff, or until deadline if that is sooner. It
// returns false at the deadline and an error when ctx ends.
func waitDir(ctx context.Context, deadline time.Time) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	rem := time.Until(deadline)
	if rem <= 0 {
		return false, nil
	}
	t := time.NewTimer(min(dirLockBackoff, rem))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-t.C:
		return true, nil
	}
}

func currentState(objPath, genPath string) (exists bool, gen int64, err error) {
	fi, err := os.Stat(objPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, 0, nil
		}
		return false, 0, err
	}
	if fi.IsDir() {
		return false, 0, fmt.Errorf("%s is a directory", objPath)
	}
	gen, err = readGenFile(genPath)
	if err != nil {
		return false, 0, err
	}
	return true, gen, nil
}

func readGenFile(genPath string) (int64, error) {
	b, err := os.ReadFile(genPath) //nolint:gosec // validated under d.root by cleanName
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 1, nil
		}
		return 0, err
	}
	gen, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil || gen <= 0 {
		return 0, fmt.Errorf("invalid generation file %s", genPath)
	}
	return gen, nil
}

func writeGenFile(genPath string, gen int64) error {
	return writeTempAndRename(genPath, func(w io.Writer) error {
		_, err := w.Write(strconv.AppendInt(nil, gen, 10))
		return err
	})
}

func writeTempAndRename(dest string, writeFn func(io.Writer) error) (err error) {
	dir := filepath.Dir(dest)
	f, err := os.CreateTemp(dir, "."+filepath.Base(dest)+".tmp-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	if err = writeFn(f); err != nil {
		return err
	}
	if err = errors.Join(f.Chmod(0o644), f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), dest)
}
