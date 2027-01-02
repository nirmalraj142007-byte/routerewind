package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/bench"
	"github.com/nirmalraj142007-byte/routerewind/internal/baseline"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
)

type latencyOpts struct {
	dir, out, mix string
	label         string
	days          int
	structs       string
	n, warmup     int
	maxTime       time.Duration
}

// batch is how many lookups share one pair of clock readings.
const batch = 64

// defaultBenchDir is the Makefile's RR_BENCH_DIR.
const defaultBenchDir = "data/bench"

func benchDir() string { return cmp.Or(os.Getenv(bench.EnvDir), defaultBenchDir) }

func parseLatencyFlags(args []string) (latencyOpts, error) {
	var o latencyOpts
	fs := flag.NewFlagSet("latency", flag.ContinueOnError)
	fs.StringVar(&o.dir, "dir", benchDir(), "benchmark inputs (default $"+bench.EnvDir+", or "+defaultBenchDir+")")
	fs.StringVar(&o.out, "out", "results", "results directory")
	fs.StringVar(&o.mix, "mix", bench.MixHeadline, "query mix: headline (pre-registered 70/20/10) or miss (supplementary)")
	size := fs.String("size", "7d", "input size")
	fs.StringVar(&o.label, "label", "", "added to the output file name, e.g. pinned-run1")
	fs.StringVar(&o.structs, "struct", "", "structures, comma-separated, timed in this order (default all)")
	fs.IntVar(&o.n, "n", bench.Queries, "timed lookups per structure")
	fs.IntVar(&o.warmup, "warmup", 100_000, "untimed lookups per structure first")
	fs.DurationVar(&o.maxTime, "max-time", time.Minute, "stop timing a structure after this long even if fewer than -n lookups ran (the count is reported)")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	var err error
	switch {
	case fs.NArg() > 0:
		return o, fmt.Errorf("latency: unexpected arguments: %v", fs.Args())
	case o.n < batch || o.warmup < 0:
		return o, fmt.Errorf("latency: -n must be at least %d and -warmup not negative", batch)
	case o.mix != bench.MixHeadline && o.mix != bench.MixMiss:
		return o, fmt.Errorf("latency: unknown -mix %q", o.mix)
	}
	if o.days, err = bench.ParseSize(*size); err != nil {
		return o, fmt.Errorf("latency: %w", err)
	}
	return o, nil
}

type latencyRow struct {
	name, note          string
	bytes               int64
	p50, p90, p99, p999 float64
	mean                float64
	timed               int
	skipped             string
}

// runLatency times every structure's lookups one batch at a time and writes
// the percentiles, memory, the B2b frontier and the DDR-2 inputs to
// results/raw/bench/<date>-latency-<size>-local.txt.
func runLatency(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	o, err := parseLatencyFlags(args)
	if err != nil {
		return err
	}
	structs, err := bench.Select(o.structs)
	if err != nil {
		return fmt.Errorf("latency: %w", err)
	}
	in, err := bench.LoadStream(o.dir, o.days)
	if err != nil {
		return fmt.Errorf("latency: %w", err)
	}
	qs, seed, err := bench.LoadQueries(o.dir, o.mix, o.days)
	if err != nil {
		return fmt.Errorf("latency: %w", err)
	}
	events := bench.Events(in)
	setBytes, err := bench.SetTableBytes(in)
	if err != nil {
		return fmt.Errorf("latency: %w", err)
	}
	lpmBytes, prefixes, err := bench.LPMBytes(in)
	if err != nil {
		return fmt.Errorf("latency: %w", err)
	}

	var rows []latencyRow
	cq := qs[:min(10_000, len(qs))]
	var want []bench.Answer
	if o.structs != "" { // the index may come later, or not at all
		if want, err = bench.Reference(in, cq); err != nil {
			return fmt.Errorf("latency: %w", err)
		}
	}
	for _, s := range structs {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("latency: %w", err)
		}
		row := latencyRow{name: s.Name, note: s.Note}
		if !s.Runs(o.days) {
			row.skipped = fmt.Sprintf("not run: %s runs at 1d and 3d only (R43)", s.Name)
			rows = append(rows, row)
			continue
		}
		if s.Name == "b3daily" { // its snapshots outweigh the other inputs, so only it has them
			if in.Daily, err = bench.LoadDaily(o.dir, o.days); err != nil {
				return fmt.Errorf("latency: %w", err)
			}
		}
		built, err := s.Measure(in)
		in.Daily = nil
		if errors.Is(err, baseline.ErrOverBudget) {
			row.skipped = "memory guard refused, extrapolated (not measured): " + err.Error()
			rows = append(rows, row)
			continue
		}
		if err != nil {
			return fmt.Errorf("latency: %w", err)
		}
		switch {
		case s.Name == "rr":
			want = bench.Record(built.Lookup, cq)
		case s.Exact:
			if n, first := bench.Check(want, built.Lookup, cq); n > 0 {
				return fmt.Errorf("latency: %s: %d of %d answers differ from the index's; first: %s", s.Name, n, len(cq), first)
			}
		}
		row.bytes = built.Bytes
		row.p50, row.p90, row.p99, row.p999, row.mean, row.timed = timeLookups(built.Lookup, qs, o.warmup, o.n, o.maxTime)
		log.Info("latency", "struct", s.Name, "MB", float64(built.Bytes)/1e6, "p50", row.p50, "p99", row.p99)
		rows = append(rows, row)
	}

	text := renderLatency(o, in, len(qs), seed, events, prefixes, setBytes, lpmBytes, rows)
	if _, err := io.WriteString(stdout, text); err != nil {
		return fmt.Errorf("latency: %w", err)
	}
	dir := filepath.Join(o.out, "raw", "bench")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("latency: %w", err)
	}
	mix := ""
	if o.mix != bench.MixHeadline {
		mix = "-" + o.mix
	}
	label := ""
	if o.label != "" {
		label = "-" + o.label
	}
	path := filepath.Join(dir, fmt.Sprintf("%s-latency%s-%s%s-local.txt", time.Now().UTC().Format("2006-01-02"), mix, bench.Size(o.days), label))
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil { //nolint:gosec // committed evidence
		return fmt.Errorf("latency: %w", err)
	}
	return nil
}

// timeLookups warms up, then times n lookups in batches of 64 (fewer if
// maxTime runs out first) and returns the percentiles and mean of the
// per-batch mean, in ns per lookup, and the number of lookups timed.
func timeLookups(lookup bench.Lookup, qs []oracle.Query, warmup, n int, maxTime time.Duration) (p50, p90, p99, p999, mean float64, timed int) {
	sink := 0
	for i := range warmup {
		q := &qs[i%len(qs)]
		if _, o, ok := lookup(q.IP, q.T); ok {
			sink += len(o)
		}
	}
	per := make([]float64, n/batch)
	i := 0
	began := time.Now()
	for b := range per {
		if time.Since(began) > maxTime {
			per = per[:b]
			break
		}
		start := time.Now()
		for range batch {
			q := &qs[i]
			if i++; i == len(qs) {
				i = 0
			}
			if _, o, ok := lookup(q.IP, q.T); ok {
				sink += len(o)
			}
		}
		per[b] = float64(time.Since(start).Nanoseconds()) / batch
	}
	if sink < 0 { // keeps the lookups' results live
		panic("unreachable")
	}
	total := 0.0
	for _, v := range per {
		total += v
	}
	slices.Sort(per)
	pct := func(p float64) float64 { // nearest rank
		return per[max(0, int(math.Ceil(p*float64(len(per))))-1)]
	}
	return pct(0.50), pct(0.90), pct(0.99), pct(0.999), total / float64(len(per)), len(per) * batch
}

func renderLatency(o latencyOpts, in *bench.Input, nq int, seed int64, events, prefixes int, setBytes, lpmBytes int64, rows []latencyRow) string {
	var sb strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&sb, format, a...) }
	mb := func(n int64) string { return fmt.Sprintf("%.1f", float64(n)/1e6) }
	p("%s\n", bench.Header())
	p("cpus usable by this process (affinity mask at start, runtime.NumCPU): %d\n", runtime.NumCPU())
	mixLabel := "headline (pre-registered 70/20/10)"
	if o.mix == bench.MixMiss {
		mixLabel = "miss (SUPPLEMENTARY: half the queries miss; not the headline)"
	}
	p("latency · size=%s · window [%s, %s) from %s · collector %s · %d peers · E=%d events · P=%d prefixes\n",
		bench.Size(o.days), time.Unix(in.Base, 0).UTC().Format(time.RFC3339), time.Unix(in.End, 0).UTC().Format(time.RFC3339),
		in.From, in.Collector, in.Peers, events, prefixes)
	p("queries: mix=%s · %d saved queries · seed=%d · timed lookups per structure n=%d · warm-up %d lookups\n",
		mixLabel, nq, seed, o.n, o.warmup)
	p("method: each structure is built alone and measured with metrics.MeasureBytes (live-heap delta after GC, set table included), checked against the index on 10,000 queries (B3 excepted), warmed up, then timed in batches of %d consecutive lookups with one time.Now pair per batch; each batch's elapsed time is divided by %d and the percentiles below are over those per-batch means (%d batches), which bounds timer overhead but smooths tails within a batch. A structure is timed for n lookups or until %s have passed, whichever comes first; the 'timed' column gives the lookups actually timed (fewer than n only for structures slower than %.0f ns per lookup). Lookups resolve the answer to its origin ASNs; 0 allocations per lookup (see BenchmarkLookup -benchmem).\n",
		batch, batch, o.n/batch, o.maxTime, float64(o.maxTime.Nanoseconds())/float64(o.n))
	p("\n%-15s %9s %12s %9s %9s %9s %9s %9s %9s\n", "struct", "MB", "bytes/event", "p50 ns", "p90 ns", "p99 ns", "p99.9 ns", "mean ns", "timed")
	var rr int64
	for _, r := range rows {
		if r.skipped != "" {
			p("%-15s %s\n", r.name, r.skipped)
			continue
		}
		if r.name == "rr" {
			rr = r.bytes
		}
		p("%-15s %9s %12.1f %9.1f %9.1f %9.1f %9.1f %9.1f %9d\n", r.name, mb(r.bytes), float64(r.bytes)/float64(events), r.p50, r.p90, r.p99, r.p999, r.mean, r.timed)
	}
	p("\nnotes:\n")
	for _, r := range rows {
		if r.note != "" {
			p("- %s: %s\n", r.name, r.note)
		}
	}
	p("- set table (one copy inside every structure's MB): %s MB\n", mb(setBytes))
	p("- bart LPM table alone for the %d prefixes (DDR-2 input; HeapAlloc delta of building only the LPM): %s MB\n", prefixes, mb(lpmBytes))

	if !slices.ContainsFunc(rows, func(r latencyRow) bool { return strings.HasPrefix(r.name, "b2b-") }) {
		return sb.String()
	}
	p("\nB2b frontier (memory vs latency) against rr (%s MB):\n", mb(rr))
	reaches := false
	for _, r := range rows {
		if !strings.HasPrefix(r.name, "b2b-") || r.skipped != "" {
			continue
		}
		p("  %-15s %9s MB (%.2fx rr)  p50 %9.1f ns (%.1fx rr)  p99 %9.1f ns (%.1fx rr)\n", r.name, mb(r.bytes), ratio(float64(r.bytes), float64(rr)),
			r.p50, ratio(r.p50, rowOf(rows, "rr").p50), r.p99, ratio(r.p99, rowOf(rows, "rr").p99))
		if r.bytes <= rr {
			reaches = true
		}
	}
	if !reaches {
		p("  memory-matching k: none. No B2b in the sweep uses rr's memory or less; the largest k keeps one checkpoint table plus the log, its floor, so no k reaches it.\n")
	}
	return sb.String()
}

func rowOf(rows []latencyRow, name string) latencyRow {
	for _, r := range rows {
		if r.name == name {
			return r
		}
	}
	return latencyRow{}
}

func ratio(a, b float64) float64 {
	if b == 0 {
		return 0
	}
	return a / b
}
