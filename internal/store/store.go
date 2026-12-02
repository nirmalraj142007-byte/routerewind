// Package store defines the object storage interface used by RouteRewind and
// provides local-filesystem and Google Cloud Storage implementations.
package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Attrs describes the size and current generation of a stored object.
type Attrs struct {
	Size       int64
	Generation int64
}

// Sentinel errors returned (wrapped) by Store implementations.
var (
	ErrNotFound     = errors.New("store: not found")
	ErrPrecondition = errors.New("store: precondition failed")
	ErrExists       = errors.New("store: already exists")
)

// ReaderAtCloser supports random-access reads over a stored object.
type ReaderAtCloser interface {
	io.ReaderAt
	io.Closer
}

// Store is a generation-aware object store supporting optimistic compare-and-swap.
type Store interface {
	Attrs(ctx context.Context, name string) (Attrs, error)
	ReaderAt(ctx context.Context, name string) (ReaderAtCloser, Attrs, error)
	Read(ctx context.Context, name string) ([]byte, Attrs, error)
	Create(ctx context.Context, name string, r io.Reader) (Attrs, error)
	WriteIfGeneration(ctx context.Context, name string, gen int64, data []byte) (Attrs, error)
	Delete(ctx context.Context, name string) error
	List(ctx context.Context, prefix string) ([]string, error)
}

// cleanName validates a slash-separated object name so it cannot escape a
// local root or collide with Dir sidecar files.
func cleanName(name string) (string, error) {
	if name == "" {
		return "", errors.New("store: empty object name")
	}
	if strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") || strings.Contains(name, "\\") {
		return "", fmt.Errorf("store: invalid object name %q", name)
	}
	for seg := range strings.SplitSeq(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("store: invalid object name %q", name)
		}
	}
	if strings.HasSuffix(name, ".gen") || strings.HasSuffix(name, ".lock") {
		return "", fmt.Errorf("store: reserved suffix in object name %q", name)
	}
	return name, nil
}
