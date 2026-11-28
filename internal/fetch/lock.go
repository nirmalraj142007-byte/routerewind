package fetch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ReadLock reads a lockfile. A missing file is reported with an error that
// satisfies errors.Is(err, fs.ErrNotExist).
func ReadLock(path string) (Lock, error) {
	b, err := os.ReadFile(path) //nolint:gosec // operator-supplied lockfile path
	if err != nil {
		return Lock{}, fmt.Errorf("read lock: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var l Lock
	if err := dec.Decode(&l); err != nil {
		return Lock{}, fmt.Errorf("parse lock %s: %w", path, err)
	}
	return l, nil
}

// WriteLock writes l as canonical JSON (entries sorted by Path, times in UTC,
// 2-space indent, trailing newline) so diffs stay stable. The write is atomic:
// a temporary file in the same directory is fsynced and renamed into place.
func WriteLock(path string, l Lock) error {
	b, err := encodeLock(l)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("write lock: %w", err)
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("write lock: %w", err)
	}
	// Clean up on failure; after a successful rename the temp name is gone
	// and Remove's ErrNotExist is expected, so its error is ignored.
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write lock: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write lock: fsync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write lock: %w", err)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil { //nolint:gosec // committed, non-secret file
		return fmt.Errorf("write lock: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("write lock: %w", err)
	}
	return nil
}

func encodeLock(l Lock) ([]byte, error) {
	c := Lock{
		Collector: l.Collector,
		Windows:   make(map[string]Window, len(l.Windows)),
		Entries:   slices.Clone(l.Entries),
	}
	for name, w := range l.Windows {
		c.Windows[name] = Window{From: w.From.UTC(), To: w.To.UTC()}
	}
	if c.Entries == nil {
		c.Entries = []Entry{}
	}
	slices.SortStableFunc(c.Entries, func(a, b Entry) int { return strings.Compare(a.Path, b.Path) })
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode lock: %w", err)
	}
	return append(b, '\n'), nil
}

// Merge adds entries to the lock without dropping existing ones. An entry
// with the same Path replaces the old one only when it carries a checksum,
// so a failed or partial run never erases what an earlier run recorded.
func (l *Lock) Merge(entries []Entry) {
	idx := make(map[string]int, len(l.Entries))
	for i, e := range l.Entries {
		idx[e.Path] = i
	}
	for _, e := range entries {
		i, ok := idx[e.Path]
		switch {
		case !ok:
			idx[e.Path] = len(l.Entries)
			l.Entries = append(l.Entries, e)
		case e.SHA256 != "" || l.Entries[i].SHA256 == "":
			l.Entries[i] = e
		}
	}
}

// Checksums maps Path to the recorded entry, for entries with a SHA-256.
func (l Lock) Checksums() map[string]Entry {
	m := make(map[string]Entry, len(l.Entries))
	for _, e := range l.Entries {
		if e.SHA256 != "" {
			m[e.Path] = e
		}
	}
	return m
}
