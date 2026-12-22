package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/netip"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/nirmalraj142007-byte/routerewind/bench"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
)

const (
	gcForced      = 20  // timed runtime.GC calls
	responseBytes = 256 // allocated per lookup, as a server's response would be
)

// Metrics the study samples.
const (
	mCycles    = "/gc/cycles/total:gc-cycles"
	mPauses    = "/gc/pauses:seconds"
	mGCCPU     = "/cpu/classes/gc/total:cpu-seconds"
	mCPU       = "/cpu/classes/total:cpu-seconds"
	mAssist    = "/cpu/classes/gc/mark/assist:cpu-seconds"
	mDedicated = "/cpu/classes/gc/mark/dedicated:cpu-seconds"
	mIdle      = "/cpu/classes/gc/mark/idle:cpu-seconds"
	mLive      = "/gc/heap/live:bytes"
	mObjects   = "/gc/heap/objects:objects"
	mScan      = "/gc/scan/heap:bytes"
)

var gcMetrics = [...]string{mCycles, mPauses, mGCCPU, mCPU, mAssist, mDedicated, mIdle, mLive, mObjects, mScan}

// flatQuery is a query without pointers (a netip.Addr holds one), so the
// saved queries add nothing to what the collector has to mark.
type flatQuery struct {
	addr [16]byte
	t    int64
	v4   bool
}

func flatten(qs []oracle.Query) []flatQuery {
	out := make([]flatQuery, len(qs))
	for i, q := range qs {
		out[i] = flatQuery{t: q.T, v4: q.IP.Is4()}
		if out[i].v4 {
			a := q.IP.As4()
			copy(out[i].addr[:], a[:])
		} else {
			out[i].addr = q.IP.As16()
		}
	}
	return out
}

func (q *flatQuery) ip() netip.Addr {
	if q.v4 {
		return netip.AddrFrom4([4]byte(q.addr[:4]))
	}
	return netip.AddrFrom16(q.addr)
}

// gcSample is one reading of gcMetrics, with the lookups done by then.
type gcSample struct {
	at                                  time.Time
	lookups                             int64
	cycles                              uint64
	pauses                              []uint64 // histogram counts
	edges                               []float64
	gc, cpu, assist, dedicated, idleCPU float64
	live, objects, scan                 uint64
}

func (s *gcSample) mark() float64 { return s.assist + s.dedicated + s.idleCPU }

func readGC() (gcSample, error) {
	ms := make([]metrics.Sample, len(gcMetrics))
	for i, n := range gcMetrics {
		ms[i].Name = n
	}
	metrics.Read(ms)
	s := gcSample{at: time.Now()}
	for i := range ms {
		v := ms[i].Value
		if v.Kind() == metrics.KindBad {
			return s, fmt.Errorf("gcstudy: this Go has no metric %s", ms[i].Name)
		}
		switch ms[i].Name {
		case mCycles:
			s.cycles = v.Uint64()
		case mPauses:
			h := v.Float64Histogram()
			s.pauses, s.edges = slices.Clone(h.Counts), slices.Clone(h.Buckets)
		case mGCCPU:
			s.gc = v.Float64()
		case mCPU:
			s.cpu = v.Float64()
		case mAssist:
			s.assist = v.Float64()
		case mDedicated:
			s.dedicated = v.Float64()
		case mIdle:
			s.idleCPU = v.Float64()
		case mLive:
			s.live = v.Uint64()
		case mObjects:
			s.objects = v.Uint64()
		case mScan:
			s.scan = v.Uint64()
		}
	}
	return s, nil
}

// pauseQuantile is the upper edge, in seconds, of the histogram bucket that
// holds the q-quantile of the pauses between a and b (0 if there were none).
func pauseQuantile(a, b *gcSample, q float64) (sec float64, pauses uint64) {
	diff := make([]uint64, len(b.pauses))
	for i := range diff {
		diff[i] = b.pauses[i] - a.pauses[i]
		pauses += diff[i]
	}
	if pauses == 0 {
		return 0, 0
	}
	rank := uint64(math.Ceil(q * float64(pauses)))
	var seen uint64
	for i, n := range diff {
		if seen += n; seen >= rank {
			if hi := b.edges[i+1]; !math.IsInf(hi, 1) {
				return hi, pauses
			}
			return b.edges[i], pauses
		}
	}
	return 0, pauses
}

// forcedGC is part 1: runtime.GC timed gcForced times.
type forcedGC struct {
	median, p90   float64 // ms
	markMS        float64 // mark CPU per collection, ms
	live, objects uint64
	scan          uint64
}

func forceGCs() (forcedGC, error) {
	runtime.GC()
	runtime.GC()
	before, err := readGC()
	if err != nil {
		return forcedGC{}, err
	}
	ms := make([]float64, gcForced)
	for i := range ms {
		start := time.Now()
		runtime.GC()
		ms[i] = float64(time.Since(start).Nanoseconds()) / 1e6
	}
	after, err := readGC()
	if err != nil {
		return forcedGC{}, err
	}
	slices.Sort(ms)
	return forcedGC{
		median: (ms[gcForced/2-1] + ms[gcForced/2]) / 2,
		p90:    ms[int(math.Ceil(0.9*gcForced))-1],
		markMS: 1e3 * (after.mark() - before.mark()) / float64(after.cycles-before.cycles),
		live:   after.live, objects: after.objects, scan: after.scan,
	}, nil
}

// worker is one load goroutine's state, a cache line apart from the next.
type worker struct {
	response []byte // the last response: makes each one escape to the heap
	n        atomic.Int64
	_        [96]byte
}

// load is part 2: GOMAXPROCS goroutines look up for dur, each lookup
// allocating a response; rate is the total lookups per second to hold, or 0
// for as fast as possible. It returns the readings, one a second, the first
// taken just before the load starts.
func load(ctx context.Context, lookup bench.Lookup, qs []flatQuery, dur time.Duration, rate float64) ([]gcSample, error) {
	const chunk = 256 // lookups between looks at the clock and the context
	ws := make([]worker, runtime.GOMAXPROCS(0))
	runtime.GC()
	first, err := readGC()
	if err != nil {
		return nil, err
	}
	samples := []gcSample{first}
	ctx, cancel := context.WithTimeout(ctx, dur)
	defer cancel()
	var g errgroup.Group
	began := time.Now()
	for w := range ws {
		g.Go(func() error {
			me := &ws[w]
			i := w * len(qs) / len(ws)
			for ctx.Err() == nil {
				for range chunk {
					q := &qs[i]
					if i++; i == len(qs) {
						i = 0
					}
					p, origins, ok := lookup(q.ip(), q.t)
					buf := make([]byte, responseBytes)
					if ok {
						buf[0] = byte(p.Bits()) //nolint:gosec // 0..128
						for j, o := range origins[:min(len(origins), 8)] {
							buf[1+j] = byte(o) //nolint:gosec // any byte will do
						}
					}
					me.response = buf
				}
				n := me.n.Add(chunk)
				if rate > 0 {
					due := time.Duration(float64(n) * float64(len(ws)) / rate * 1e9)
					if d := due - time.Since(began); d > 0 {
						select {
						case <-time.After(d):
						case <-ctx.Done():
						}
					}
				}
			}
			return nil
		})
	}
	total := func() (n int64) {
		for w := range ws {
			n += ws[w].n.Load()
		}
		return n
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var rerr error
	for done := false; !done && rerr == nil; {
		select {
		case <-tick.C:
		case <-ctx.Done():
			done = true
		}
		var s gcSample
		if s, rerr = readGC(); rerr == nil {
			s.lookups = total()
			samples = append(samples, s)
		}
	}
	cancel()
	return samples, errors.Join(rerr, g.Wait())
}

type gcResult struct {
	name         string
	bytes        int64
	forced       forcedGC
	full, steady []gcSample
}

// runGCStudy measures what the garbage collector pays to keep each structure
// live (R47): forced collections, then a server-like load.
func runGCStudy(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	fs := flag.NewFlagSet("gcstudy", flag.ContinueOnError)
	dir := fs.String("dir", benchDir(), "benchmark inputs (default $"+bench.EnvDir+", or "+defaultBenchDir+")")
	out := fs.String("out", "results", "results directory")
	size := fs.String("size", "28d", "input size")
	structs := fs.String("struct", "rr,b0p", "structures, comma-separated")
	dur := fs.Duration("dur", time.Minute, "length of each load phase")
	rate := fs.Float64("rate", 2e6, "lookups per second of the second, equal-load phase (0 leaves it out)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	days, err := bench.ParseSize(*size)
	switch {
	case err != nil:
		return fmt.Errorf("gcstudy: %w", err)
	case fs.NArg() > 0:
		return fmt.Errorf("gcstudy: unexpected arguments: %v", fs.Args())
	case *dur < time.Second || *rate < 0:
		return errors.New("gcstudy: -dur must be at least 1s and -rate not negative")
	}
	var chosen []bench.Structure
	for n := range strings.SplitSeq(*structs, ",") {
		i := slices.IndexFunc(bench.Structures(), func(s bench.Structure) bool { return s.Name == strings.TrimSpace(n) })
		if i < 0 {
			return fmt.Errorf("gcstudy: unknown structure %q", n)
		}
		s := bench.Structures()[i]
		if !s.Runs(days) || !s.Exact {
			return fmt.Errorf("gcstudy: %s does not run here", s.Name)
		}
		chosen = append(chosen, s)
	}

	header := bench.Header() // power source at the start
	raw, seed, err := bench.LoadQueries(*dir, bench.MixHeadline, days)
	if err != nil {
		return fmt.Errorf("gcstudy: %w", err)
	}
	check := slices.Clone(raw[:min(10_000, len(raw))])
	qs := flatten(raw)
	raw = nil //nolint:ineffassign,wastedassign // frees the queries that hold pointers
	control, err := forceGCs()
	if err != nil {
		return err
	}

	var results []gcResult
	var want []bench.Answer
	window := ""
	for _, s := range chosen {
		built, desc, err := buildAlone(*dir, days, s)
		if err != nil {
			return err
		}
		window = desc
		if want == nil {
			want = bench.Record(built.Lookup, check)
		} else if n, first := bench.Check(want, built.Lookup, check); n > 0 {
			return fmt.Errorf("gcstudy: %s: %d of %d answers differ from %s's; first: %s", s.Name, n, len(check), chosen[0].Name, first)
		}
		debug.FreeOSMemory()
		r := gcResult{name: s.Name, bytes: built.Bytes}
		if r.forced, err = forceGCs(); err != nil {
			return err
		}
		log.Info("gcstudy: forced", "struct", s.Name, "median_ms", r.forced.median, "p90_ms", r.forced.p90)
		if r.full, err = load(ctx, built.Lookup, qs, *dur, 0); err != nil {
			return err
		}
		if *rate > 0 {
			if r.steady, err = load(ctx, built.Lookup, qs, *dur, *rate); err != nil {
				return err
			}
		}
		runtime.KeepAlive(built)
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("gcstudy: %w", err)
		}
		log.Info("gcstudy: load done", "struct", s.Name)
		results = append(results, r)
	}

	text := header + "\n" + window + "\n" + renderGC(results, control, seed, *dur, *rate)
	if _, err := io.WriteString(stdout, text); err != nil {
		return fmt.Errorf("gcstudy: %w", err)
	}
	return writeEvidence(filepath.Join(*out, "raw", "gc", time.Now().UTC().Format(time.DateOnly)+"-local.txt"), text)
}

// buildAlone builds s and lets go of its input.
func buildAlone(dir string, days int, s bench.Structure) (*bench.Built, string, error) {
	in, err := bench.LoadStream(dir, days)
	if err != nil {
		return nil, "", fmt.Errorf("gcstudy: %w", err)
	}
	built, err := s.Measure(in)
	if err != nil {
		return nil, "", fmt.Errorf("gcstudy: %w", err)
	}
	return built, fmt.Sprintf("gcstudy · size=%s · window [%s, %s) · collector %s · %d peers · E=%d events",
		bench.Size(days), rfc3339(in.Base), rfc3339(in.End), in.Collector, in.Peers, bench.Events(in)), nil
}

func renderGC(rs []gcResult, control forcedGC, seed int64, dur time.Duration, rate float64) string {
	var sb strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&sb, format, a...) }
	row := func(name, format string, f func(r *gcResult) float64) {
		p("%-46s", name)
		for i := range rs {
			p(" %12s", fmt.Sprintf(format, f(&rs[i])))
		}
		if len(rs) == 2 {
			if a, b := f(&rs[0]), f(&rs[1]); a > 0 {
				p(" %11.2fx", b/a)
			} else {
				p(" %12s", "-")
			}
		}
		p("\n")
	}
	head := func(title string) {
		p("\n%-46s", title)
		for _, r := range rs {
			p(" %12s", r.name)
		}
		if len(rs) == 2 {
			p(" %12s", rs[1].name+"/"+rs[0].name)
		}
		p("\n")
	}

	p("method: each structure is built, its input is dropped, and it alone stays live beside the 1M saved queries (headline mix, seed=%d), which are held without pointers. GOGC=100 (default), no memory limit.\n", seed)
	p("(1) runtime.GC() timed %d times on the idle process. Wall time: all %d Ps mark in parallel. Mark CPU is the assist + dedicated + idle mark time per collection.\n", gcForced, runtime.GOMAXPROCS(0))
	p("(2) GOMAXPROCS goroutines look up for %s as fast as they can, each lookup allocating a %d-byte response; runtime/metrics read every second.\n", dur, responseBytes)
	if rate > 0 {
		p("(3) the same, held at %.1fM lookups/s in total, so both structures serve the same load and allocate at the same rate.\n", rate/1e6)
	}
	p("CPU figures are differences of /cpu/classes counters from just before the load to the last reading; the runtime updates them at the end of each GC cycle. Pause quantiles are upper bucket edges of /gc/pauses:seconds, which counts every stop-the-world pause (two per cycle).\n")
	p("control: with only the queries live, runtime.GC() takes %.2f ms (median), %.2f ms p90, %.2f ms mark CPU; %d objects, %.2f MB scannable.\n",
		control.median, control.p90, control.markMS, control.objects, float64(control.scan)/1e6)

	head("(1) forced collections, idle")
	row("structure, MB (metrics.MeasureBytes)", "%.1f", func(r *gcResult) float64 { return float64(r.bytes) / 1e6 })
	row("live heap, MB (queries included)", "%.1f", func(r *gcResult) float64 { return float64(r.forced.live) / 1e6 })
	row("live heap objects", "%.0f", func(r *gcResult) float64 { return float64(r.forced.objects) })
	row("scannable heap, MB (/gc/scan/heap)", "%.2f", func(r *gcResult) float64 { return float64(r.forced.scan) / 1e6 })
	row("runtime.GC() median, ms", "%.2f", func(r *gcResult) float64 { return r.forced.median })
	row("runtime.GC() p90, ms", "%.2f", func(r *gcResult) float64 { return r.forced.p90 })
	row("mark CPU per collection, ms", "%.2f", func(r *gcResult) float64 { return r.forced.markMS })

	loads := func(title string, of func(r *gcResult) []gcSample) {
		head(title)
		ends := func(r *gcResult) (a, b *gcSample) { s := of(r); return &s[0], &s[len(s)-1] }
		diff := func(f func(s *gcSample) float64) func(r *gcResult) float64 {
			return func(r *gcResult) float64 { a, b := ends(r); return f(b) - f(a) }
		}
		lookups := diff(func(s *gcSample) float64 { return float64(s.lookups) })
		cycles := diff(func(s *gcSample) float64 { return float64(s.cycles) })
		mark := diff((*gcSample).mark)
		row("lookups, millions/s", "%.2f", func(r *gcResult) float64 {
			a, b := ends(r)
			return lookups(r) / b.at.Sub(a.at).Seconds() / 1e6
		})
		row("GC cycles", "%.0f", cycles)
		row("GC share of CPU, % (gc/total / total)", "%.2f", func(r *gcResult) float64 {
			return 100 * diff(func(s *gcSample) float64 { return s.gc })(r) / diff(func(s *gcSample) float64 { return s.cpu })(r)
		})
		row("GC CPU, s", "%.2f", diff(func(s *gcSample) float64 { return s.gc }))
		row("mark CPU, s (assist + dedicated + idle)", "%.2f", mark)
		row("mark assist CPU, s", "%.3f", diff(func(s *gcSample) float64 { return s.assist }))
		row("idle mark CPU, s (on otherwise idle Ps)", "%.2f", diff(func(s *gcSample) float64 { return s.idleCPU }))
		row("mark CPU per cycle, ms", "%.2f", func(r *gcResult) float64 { return 1e3 * mark(r) / cycles(r) })
		row("mark CPU per million lookups, ms", "%.2f", func(r *gcResult) float64 { return 1e9 * mark(r) / lookups(r) })
		for _, q := range []float64{0.5, 0.99, 1} {
			row(fmt.Sprintf("GC pause p%g, us", 100*q), "%.0f", func(r *gcResult) float64 {
				a, b := ends(r)
				v, _ := pauseQuantile(a, b, q)
				return 1e6 * v
			})
		}
	}
	loads("(2) as fast as possible", func(r *gcResult) []gcSample { return r.full })
	if rate > 0 {
		loads(fmt.Sprintf("(3) equal load, %.1fM lookups/s", rate/1e6), func(r *gcResult) []gcSample { return r.steady })
	}

	series := func(title string, s []gcSample) {
		p("\n%s: per second\n%4s %10s %7s %8s %11s %12s\n", title, "s", "Mlookups/s", "cycles", "GC CPU%", "assist ms", "pause p99 us")
		for i := 1; i < len(s); i++ {
			a, b := &s[i-1], &s[i]
			dt := b.at.Sub(a.at).Seconds()
			if dt < 0.5 {
				continue // the last reading, right after a tick
			}
			share := 0.0
			if d := b.cpu - a.cpu; d > 0 {
				share = 100 * (b.gc - a.gc) / d
			}
			q, _ := pauseQuantile(a, b, 0.99)
			p("%4.0f %10.2f %7d %8.2f %11.2f %12.0f\n", b.at.Sub(s[0].at).Seconds(), float64(b.lookups-a.lookups)/dt/1e6,
				b.cycles-a.cycles, share, 1e3*(b.assist-a.assist), 1e6*q)
		}
	}
	for _, r := range rs {
		series("(2) "+r.name, r.full)
	}
	if rate > 0 {
		for _, r := range rs {
			series("(3) "+r.name, r.steady)
		}
	}
	return sb.String()
}
