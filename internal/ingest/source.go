// Package ingest builds generations: a full backfill from a table dump, and
// incremental runs that continue from the previous generation and its reducer
// state (blueprint §6, DDR-4). A run is a pure function of the previous
// generation, its state and the input files listed; nothing it writes is
// visible until the manifest commit.
package ingest

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
)

// Kind is the kind of an input file.
type Kind int

// Kinds of input files. A table dump sorts before an update file that starts
// at the same time.
const (
	KindRIB Kind = iota
	KindUpdates
)

func (k Kind) String() string {
	if k == KindRIB {
		return "rib"
	}
	return "updates"
}

// FileRef names one input file and the time it starts at.
type FileRef struct {
	Name  string // unique within the source, e.g. "2026.11/UPDATES/updates.20261107.0000.bz2"
	Start time.Time
	Kind  Kind
}

// Source lists and opens input files.
type Source interface {
	// Files returns the files with after < Start < upTo in input order: by
	// Start, a table dump before an update file of the same time.
	Files(ctx context.Context, after, upTo time.Time) ([]FileRef, error)
	// Open returns the file's decompressed MRT bytes.
	Open(ctx context.Context, f FileRef) (io.ReadCloser, error)
}

// SortFiles puts files in input order.
func SortFiles(files []FileRef) {
	slices.SortFunc(files, func(a, b FileRef) int {
		if c := a.Start.Compare(b.Start); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
}

// DirSource reads a local tree laid out like data/raw:
// <Root>/<Collector>/<YYYY.MM>/{RIBS,UPDATES}/{rib,updates}.YYYYMMDD.HHMM[.bz2].
type DirSource struct {
	Root, Collector string
}

// Files lists the month directories that can hold files in (after, upTo).
func (d DirSource) Files(ctx context.Context, after, upTo time.Time) ([]FileRef, error) {
	after, upTo = after.UTC(), upTo.UTC()
	var out []FileRef
	month := time.Date(after.Year(), after.Month(), 1, 0, 0, 0, 0, time.UTC)
	for ; month.Before(upTo); month = month.AddDate(0, 1, 0) {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("ingest: list: %w", err)
		}
		for _, k := range []struct {
			kind      Kind
			dir, stem string
		}{{KindRIB, "RIBS", "rib."}, {KindUpdates, "UPDATES", "updates."}} {
			rel := filepath.Join(month.Format("2006.01"), k.dir)
			entries, err := os.ReadDir(filepath.Join(d.Root, d.Collector, rel))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("ingest: list: %w", err)
			}
			for _, e := range entries {
				stamp, ok := strings.CutPrefix(e.Name(), k.stem)
				if !ok || !e.Type().IsRegular() {
					continue
				}
				stamp = strings.TrimSuffix(stamp, ".bz2")
				t, err := time.Parse("20060102.1504", stamp)
				if err != nil || !t.After(after) || !t.Before(upTo) {
					continue
				}
				out = append(out, FileRef{Name: filepath.ToSlash(filepath.Join(rel, e.Name())), Start: t, Kind: k.kind})
			}
		}
	}
	SortFiles(out)
	// A plain and a .bz2 copy of one file: keep the first (.bz2 sorts after).
	out = slices.CompactFunc(out, func(a, b FileRef) bool { return a.Kind == b.Kind && a.Start.Equal(b.Start) })
	return out, nil
}

// Open opens the file, decompressing .bz2.
func (d DirSource) Open(ctx context.Context, f FileRef) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("ingest: open %s: %w", f.Name, err)
	}
	if !filepath.IsLocal(filepath.FromSlash(f.Name)) {
		return nil, fmt.Errorf("ingest: open %s: not a local name", f.Name)
	}
	rc, err := mrt.Open(filepath.Join(d.Root, d.Collector, filepath.FromSlash(f.Name)))
	if err != nil {
		return nil, fmt.Errorf("ingest: open %s: %w", f.Name, err)
	}
	return rc, nil
}
