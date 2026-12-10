// Package fetch plans and downloads RouteViews MRT archives (and the CAIDA
// prefix2as snapshot) into a local directory, politely and resumably, and
// records every file's SHA-256 and size in a lockfile.
package fetch

import (
	"errors"
	"fmt"
	"path"
	"time"
)

// ArchiveBase is the RouteViews archive root. route-views2 files live under
// ArchiveBase/bgpdata/...; every other collector under
// ArchiveBase/<collector>/bgpdata/... (confirmed against the live archive's
// 2018.04 UPDATES and RIBS listings on 2026-11-28).
const ArchiveBase = "https://archive.routeviews.org"

// DefaultCollector is the collector whose files sit at the archive root.
const DefaultCollector = "route-views2"

const (
	updatesPeriod = 15 * time.Minute
	ribPeriod     = 2 * time.Hour
)

// ErrBadPlan reports invalid Plan arguments.
var ErrBadPlan = errors.New("fetch: invalid plan")

// Entry is one file to download. Path is slash-separated and relative to
// the download root (data/raw by default), so the lockfile is portable.
type Entry struct {
	URL    string `json:"url"`
	Path   string `json:"path"`
	SHA256 string `json:"sha256,omitempty"`
	Bytes  int64  `json:"bytes,omitempty"`
}

// Window is a named time range that was fetched.
type Window struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

// Lock is the checksummed lockfile (data/lock.json): which windows were
// fetched and the URL, SHA-256 and size of every file.
type Lock struct {
	Collector string            `json:"collector"`
	Windows   map[string]Window `json:"windows"`
	Entries   []Entry           `json:"entries"`
}

// Plan lists the RouteViews files for collector covering a time range.
//
// Update files (every 15 min) are included when from <= t < to. RIB dumps
// (every 2 h, even hours) are included on the closed range [from, to], so the
// dump at to closes the window, and the dump at or before from is always
// included because ingest needs it to initialise state. All times are UTC.
func Plan(collector string, from, to time.Time, updates, ribs bool) ([]Entry, error) {
	if !validCollector(collector) {
		return nil, fmt.Errorf("%w: collector %q", ErrBadPlan, collector)
	}
	from, to = from.UTC(), to.UTC()
	if !from.Before(to) {
		return nil, fmt.Errorf("%w: from %s is not before to %s", ErrBadPlan,
			from.Format(time.RFC3339), to.Format(time.RFC3339))
	}
	if !updates && !ribs {
		return nil, fmt.Errorf("%w: neither updates nor ribs selected", ErrBadPlan)
	}

	var out []Entry
	if updates {
		t := from.Truncate(updatesPeriod)
		if t.Before(from) {
			t = t.Add(updatesPeriod)
		}
		for ; t.Before(to); t = t.Add(updatesPeriod) {
			out = append(out, entryFor(collector, "UPDATES", "updates", t))
		}
	}
	if ribs {
		// Truncate works on absolute time; Unix epoch is an even UTC hour, so
		// this floors to the even hour at or before from.
		for t := from.Truncate(ribPeriod); !t.After(to); t = t.Add(ribPeriod) {
			out = append(out, entryFor(collector, "RIBS", "rib", t))
		}
	}
	return out, nil
}

func entryFor(collector, kind, prefix string, t time.Time) Entry {
	month := t.Format("2006.01")
	file := prefix + "." + t.Format("20060102.1504") + ".bz2"
	return Entry{
		URL:  urlFor(collector, month, kind, file),
		Path: path.Join(collector, month, kind, file),
	}
}

// urlFor builds the archive URL of one file.
func urlFor(collector, month, kind, file string) string {
	return ArchiveURL(ArchiveBase, collector, month+"/"+kind+"/"+file)
}

// ArchiveURL is the URL of rel ("2026.11/UPDATES/updates.20261107.0000.bz2")
// for collector under an archive laid out like base (ArchiveBase).
func ArchiveURL(base, collector, rel string) string {
	if collector != DefaultCollector {
		base += "/" + collector
	}
	return base + "/bgpdata/" + rel
}

// validCollector accepts RouteViews collector names such as route-views2 or
// route-views.linx, and nothing that could escape a path.
func validCollector(s string) bool {
	if s == "" || s == "." || s == ".." || len(s) > 64 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '.', r == '_':
		default:
			return false
		}
	}
	return true
}
