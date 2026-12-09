package ingest

import (
	"slices"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
)

// DefaultUpdateEvery is how often a RouteViews collector starts an update
// file: each file covers the 15 minutes from its start.
const DefaultUpdateEvery = 15 * time.Minute

// CoverageGaps returns the coverage gaps of [from, to) (R22): the spans that
// no update file covers, a file starting at s covering [s, s+every), plus the
// whole span of each bad file (one whose records did not all decode). A
// missing file, or a collector outage with no update file for `every` or more,
// leaves such a span. The gaps are in Unix seconds, as index.Build takes them;
// Build sorts them and joins those that overlap or touch.
//
// With files every `every` from an aligned start, gaps are whole multiples of
// it. Computed per run over the run's own span, they join across runs into
// the gaps one run over both spans would find (incremental equals full).
func CoverageGaps(starts []time.Time, bad []time.Time, every time.Duration, from, to time.Time) []index.Interval {
	type span struct{ s, e int64 }
	cover := make([]span, 0, len(starts))
	for _, s := range starts {
		cover = append(cover, span{s.Unix(), s.Add(every).Unix()})
	}
	slices.SortFunc(cover, func(a, b span) int { return int(a.s - b.s) })
	var out []index.Interval
	add := func(s, e int64) {
		s, e = max(s, from.Unix()), min(e, to.Unix())
		if s < e {
			out = append(out, index.Interval{Start: uint32(s), End: uint32(e)}) //nolint:gosec // MRT time range
		}
	}
	at := from.Unix() // covered up to here
	for _, c := range cover {
		if c.s > at {
			add(at, c.s)
		}
		at = max(at, c.e)
	}
	add(at, to.Unix())
	for _, b := range bad {
		add(b.Unix(), b.Add(every).Unix())
	}
	return out
}
