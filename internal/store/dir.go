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

// Dir is a local-filesystem Store rooted at a directory. Object generations
// are stored in <name>.gen sidecar files, and Create/WriteIfGeneration
// serialize per-object via exclusive <name>.lock files.
type Dir struct {
	root string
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

// Attrs returns the size and generation of name.
func (d *Dir) Attrs(ctx context.Context, name string) (Attrs, error) {
	if err := ctx.Err(); err != nil {
		return Attrs{}, fmt.Errorf("store: attrs %s: %w", name, err)
	}
	objPath, genPath, _, err := d.paths(name)
	if err != nil {
		return Attrs{}, err
	}
	fi, err := os.Stat(objPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Attrs{}, fmt.Errorf("store: attrs %s: %w", name, ErrNotFound)
		}
		return Attrs{}, fmt.Errorf("store: attrs %s: %w", name, err)
	}
	if fi.IsDir() {
		return Attrs{}, fmt.Errorf("store: attrs %s: %w", name, ErrNotFound)
	}
	gen, err := readGenFile(genPath)
	if err != nil {
		return Attrs{}, fmt.Errorf("store: attrs %s: %w", name, err)
	}
	return Attrs{Size: fi.Size(), Generation: gen}, nil
}

// ReaderAt opens name for random-access reads.
func (d *Dir) ReaderAt(ctx context.Context, name string) (ReaderAtCloser, Attrs, error) {
	if err := ctx.Err(); err != nil {
		return nil, Attrs{}, fmt.Errorf("store: open %s: %w", name, err)
	}
	objPath, genPath, _, err := d.paths(name)
	if err != nil {
		return nil, Attrs{}, err
	}
	f, err := os.Open(objPath) //nolint:gosec // validated under d.root by cleanName
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, Attrs{}, fmt.Errorf("store: open %s: %w", name, ErrNotFound)
		}
		return nil, Attrs{}, fmt.Errorf("store: open %s: %w", name, err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, Attrs{}, fmt.Errorf("store: stat %s: %w", name, err)
	}
	if fi.IsDir() {
		_ = f.Close()
		return nil, Attrs{}, fmt.Errorf("store: open %s: %w", name, ErrNotFound)
	}
	gen, err := readGenFile(genPath)
	if err != nil {
		_ = f.Close()
		return nil, Attrs{}, fmt.Errorf("store: open %s: %w", name, err)
	}
	return f, Attrs{Size: fi.Size(), Generation: gen}, nil
}

// Read reads the entire contents of name.
func (d *Dir) Read(ctx context.Context, name string) ([]byte, Attrs, error) {
	if err := ctx.Err(); err != nil {
		return nil, Attrs{}, fmt.Errorf("store: read %s: %w", name, err)
	}
	objPath, genPath, _, err := d.paths(name)
	if err != nil {
		return nil, Attrs{}, err
	}
	data, err := os.ReadFile(objPath) //nolint:gosec // validated under d.root by cleanName
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, Attrs{}, fmt.Errorf("store: read %s: %w", name, ErrNotFound)
		}
		return nil, Attrs{}, fmt.Errorf("store: read %s: %w", name, err)
	}
	gen, err := readGenFile(genPath)
	if err != nil {
		return nil, Attrs{}, fmt.Errorf("store: read %s: %w", name, err)
	}
	return data, Attrs{Size: int64(len(data)), Generation: gen}, nil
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
	defer unlock()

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
	if err := writeGenFile(genPath, 1); err != nil {
		return Attrs{}, fmt.Errorf("store: create %s: %w", name, err)
	}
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
	defer unlock()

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
	nextGen := curGen + 1
	if err := writeGenFile(genPath, nextGen); err != nil {
		return Attrs{}, fmt.Errorf("store: write %s: %w", name, err)
	}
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
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("store: lock %s: %w", name, err)
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return nil, fmt.Errorf("store: lock %s: %w", name, context.DeadlineExceeded)
		}
		wait := min(dirLockBackoff, rem)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, fmt.Errorf("store: lock %s: %w", name, ctx.Err())
		case <-t.C:
		}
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
