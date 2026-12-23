package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/nirmalraj142007-byte/routerewind/bench"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/querygen"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
)

type raceStressOpts struct {
	dir, out  string
	days      int
	dur, swap time.Duration
	readers   int
	n         int
	seed      uint64
}

func parseRaceStressFlags(args []string) (raceStressOpts, error) {
	var o raceStressOpts
	fs := flag.NewFlagSet("racestress", flag.ContinueOnError)
	fs.StringVar(&o.dir, "dir", benchDir(), "benchmark inputs (default $"+bench.EnvDir+", or "+defaultBenchDir+")")
	fs.StringVar(&o.out, "out", "results", "results directory")
	size := fs.String("size", "1d", "input size; the two generations are its first and last three quarters")
	fs.DurationVar(&o.dur, "dur", 5*time.Minute, "how long the readers run")
	fs.DurationVar(&o.swap, "swap", 10*time.Millisecond, "time between swaps")
	fs.IntVar(&o.readers, "readers", 64, "concurrent readers")
	fs.IntVar(&o.n, "n", 4_096, "sampled queries, answered by the oracle for each generation beforehand (at 1d under -race the flat scan takes about 70 ms of CPU for each)")
	fs.Uint64Var(&o.seed, "seed", 1, "seed of the queries")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	var err error
	switch {
	case fs.NArg() > 0:
		return o, fmt.Errorf("racestress: unexpected arguments: %v", fs.Args())
	case o.dur <= 0 || o.swap <= 0 || o.readers < 1 || o.n < 1:
		return o, errors.New("racestress: -dur, -swap, -readers and -n must be positive")
	}
	if o.days, err = bench.ParseSize(*size); err != nil {
		return o, fmt.Errorf("racestress: %w", err)
	}
	return o, nil
}

// stressGen is one prebuilt generation and what the oracle answers for it:
// want[i] is the answer to query i, meaningful when inside[i]; otherwise the
// query's time is outside the generation's window and Lookup must say so.
type stressGen struct {
	ix     *index.Index
	want   []oracle.Answer
	inside []bool
}

// stressGens makes two consecutive generations from in, the way the ingest job
// does: the first is built over the window's first three quarters; the second
// is merged from it and the last quarter's changes, and drops the first
// quarter. Nearly every answer differs between them (an open interval ends
// with the window, and one that began before it starts with it), so an answer
// mixed from two generations is a wrong answer.
//
// The oracle never sees an index: its intervals come from the change stream
// and are cut to each window.
func stressGens(ctx context.Context, in *bench.Input, n int, seed uint64) (gens [2]*stressGen, qs []oracle.Query, err error) {
	quarter := (in.End - in.Base) / 4
	firstEnd, cutoff := in.Base+3*quarter, in.Base+quarter
	split := len(in.Changes)
	for i, c := range in.Changes { // in time order
		if int64(c.T) >= firstEnd {
			split = i
			break
		}
	}
	a, err := index.Build(in.Base, firstEnd, in.Changes[:split], in.Sets, nil)
	if err != nil {
		return gens, nil, fmt.Errorf("racestress: %w", err)
	}
	a.Gen = 1
	b, err := index.Merge(a, in.Changes[split:], in.Sets, nil, cutoff, in.End) // generation 2
	if err != nil {
		return gens, nil, fmt.Errorf("racestress: %w", err)
	}
	if qs, err = querygen.Differential(seed, in.Base, in.End, in.Changes, n); err != nil {
		return gens, nil, fmt.Errorf("racestress: %w", err)
	}
	for i, ix := range []*index.Index{a, b} {
		if err := ix.Validate(); err != nil {
			return gens, nil, fmt.Errorf("racestress: generation %d: %w", ix.Gen, err)
		}
		g := &stressGen{ix: ix, inside: make([]bool, len(qs))}
		if g.want, err = oracleAnswers(ctx, windowIntervals(in.Changes, in.End, ix.Base, ix.End), qs); err != nil {
			return gens, nil, fmt.Errorf("racestress: %w", err)
		}
		for j, q := range qs {
			g.inside[j] = q.T >= ix.Base && q.T < ix.End
		}
		gens[i] = g
	}
	return gens, qs, nil
}

// oracleAnswers is oracle.LookupBatch on every CPU also for a small sample:
// LookupBatch itself gives a worker 1,024 queries at a time.
func oracleAnswers(ctx context.Context, iv []oracle.Interval, qs []oracle.Query) ([]oracle.Answer, error) {
	const chunk = 128
	out := make([]oracle.Answer, len(qs))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(runtime.GOMAXPROCS(0))
	for lo := 0; lo < len(qs); lo += chunk {
		hi := min(lo+chunk, len(qs))
		g.Go(func() error {
			got, err := oracle.LookupBatch(gctx, iv, qs[lo:hi], 1)
			copy(out[lo:hi], got)
			return err
		})
	}
	return out, g.Wait()
}

// windowIntervals is the oracle's interval list of the changes up to end, cut
// to the window [lo, hi).
func windowIntervals(changes []reduce.Change, end, lo, hi int64) []oracle.Interval {
	all := oracle.FromChanges(end, changes)
	kept := all[:0]
	for _, iv := range all {
		iv.Start, iv.End = max(iv.Start, lo), min(iv.End, hi)
		if iv.Start < iv.End {
			kept = append(kept, iv)
		}
	}
	return kept
}

// stressResult is what a run of swapStress counted.
type stressResult struct {
	lookups, mismatches int64
	requests, straddled int64 // requests of requestSize lookups; those during which a swap happened
	swaps               uint64
	wall                time.Duration
	examples            []string // the first few mismatches
}

// requestSize is how many lookups a reader answers from one Load, as a
// request does.
const requestSize = 16

// swapStress runs readers goroutines for dur while the caller's goroutine
// swaps the two generations through a serve.Holder every swap. A reader's only
// contact with the swapping goroutine is the Holder's atomic pointer: its
// counters are its own and are added up after it has exited, so that nothing
// else orders the two for the race detector. All readers have exited when
// swapStress returns.
func swapStress(ctx context.Context, gens [2]*stressGen, qs []oracle.Query, sets [][]uint32, readers int, swap, dur time.Duration) (stressResult, error) {
	h := &serve.Holder{}
	// Published as the poller does it, with the description made beforehand:
	// Holder.Store would scan the whole index for it at every swap.
	var snaps [2]serve.Snapshot
	for i, g := range gens {
		snaps[i] = serve.Snapshot{Index: g.ix, Meta: serve.Meta{ChangesIndexed: int64(len(g.ix.Ev)), PeersTotal: serve.IndexPeers(g.ix)}}
	}
	h.Publish(snaps[0])
	run, cancel := context.WithTimeout(ctx, dur)
	defer cancel()

	parts := make([]stressResult, readers)
	began := time.Now()
	var wg sync.WaitGroup
	for r := range readers {
		wg.Go(func() {
			var me stressResult
			next := r * len(qs) / readers
			for ok := true; ok; ok = run.Err() == nil { // at least one request
				snap := h.Snapshot()
				g := gens[snap.Index.Gen-1]
				for range requestSize {
					q := qs[next]
					res, err := snap.Index.Lookup(q.IP, q.T)
					ok := errors.Is(err, index.ErrOutsideWindow)
					if g.inside[next] {
						ok = err == nil && sameAnswer(res, g.want[next], sets)
					}
					if !ok {
						if me.mismatches++; len(me.examples) < 3 {
							me.examples = append(me.examples, fmt.Sprintf("generation %d: %v at %d: index %+v (err %v), oracle %+v (in window: %t)",
								snap.Index.Gen, q.IP, q.T, res, err, g.want[next], g.inside[next]))
						}
					}
					if next++; next == len(qs) {
						next = 0
					}
				}
				me.lookups += requestSize
				me.requests++
				if h.Snapshot() != snap {
					me.straddled++
				}
				// Readers that never yield keep every CPU for a 10 ms time
				// slice each, and the swaps would come every 50 ms, not 10.
				runtime.Gosched()
			}
			parts[r] = me
		})
	}

	// Swap i is due at began + i*swap: one that comes late, on a machine this
	// busy, does not put off the ones after it (a Ticker would drop them).
	timer := time.NewTimer(swap)
	defer timer.Stop()
	for i := 1; run.Err() == nil; i++ {
		select {
		case <-timer.C:
			h.Publish(snaps[i%2])
			timer.Reset(time.Until(began.Add(time.Duration(i+1) * swap)))
		case <-run.Done():
		}
	}
	wg.Wait()

	out := stressResult{swaps: h.Swaps(), wall: time.Since(began)}
	for _, p := range parts {
		out.lookups += p.lookups
		out.mismatches += p.mismatches
		out.requests += p.requests
		out.straddled += p.straddled
		if len(out.examples) < 10 {
			out.examples = append(out.examples, p.examples...)
		}
	}
	if err := ctx.Err(); err != nil {
		return out, fmt.Errorf("racestress: interrupted: %w", err)
	}
	return out, nil
}

// runRaceStress is R26's long run: readers check lookups against the oracle
// while two generations of real data are swapped under them, in a binary built
// with the race detector. It writes
// results/raw/concurrency/<date>-racestress-local.txt and fails on a mismatch
// or a data race.
func runRaceStress(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	o, err := parseRaceStressFlags(args)
	if err != nil {
		return err
	}
	if !raceEnabled {
		return errors.New("racestress: this binary has no race detector: use `go run -race ./cmd/rrtool racestress ...`")
	}
	in, err := bench.LoadStream(o.dir, o.days)
	if err != nil {
		return fmt.Errorf("racestress: %w", err)
	}
	log.Info("racestress: input loaded; building two generations and their oracle answers", "changes", len(in.Changes), "queries", o.n)
	began := time.Now()
	gens, qs, err := stressGens(ctx, in, o.n, o.seed)
	if err != nil {
		return err
	}
	sets := in.Sets
	from, changes := in.From, len(in.Changes)
	runtime.GC() // the change stream is garbage by now
	differ, outside := 0, [2]int{}
	for i := range qs {
		if gens[0].inside[i] != gens[1].inside[i] || gens[0].want[i] != gens[1].want[i] {
			differ++
		}
		for g := range gens {
			if !gens[g].inside[i] {
				outside[g]++
			}
		}
	}
	log.Info("racestress: generations and oracle answers ready", "took", time.Since(began).Round(time.Millisecond).String(),
		"queries", len(qs), "peak_rss_mb", peakRSS()>>20)

	before := runtime.NumGoroutine()
	res, err := swapStress(ctx, gens, qs, sets, o.readers, o.swap, o.dur)
	if err != nil {
		return err
	}
	atEnd, after := settledGoroutines(before)
	races := raceErrors()

	text := bench.Header() + "\n" +
		fmt.Sprintf("local · rrtool racestress · size=%s from=%s changes=%d · built with -race\n", bench.Size(o.days), from, changes)
	for i, g := range gens {
		text += fmt.Sprintf("generation %d: window [%s, %s) prefixes=%d events=%d · %d of the queries are outside it\n", g.ix.Gen,
			time.Unix(g.ix.Base, 0).UTC().Format(time.RFC3339), time.Unix(g.ix.End, 0).UTC().Format(time.RFC3339),
			len(g.ix.Prefixes), len(g.ix.Ev), outside[i])
	}
	text += fmt.Sprintf("queries: %d sampled (querygen.Differential, seed %d), each answered by the oracle for both generations beforehand; the answers differ for %d\n",
		len(qs), o.seed, differ) +
		fmt.Sprintf("readers=%d swap_every=%s duration=%s\n", o.readers, o.swap, res.wall.Round(time.Millisecond)) +
		fmt.Sprintf("lookups=%d (%.0f/s) requests=%d of %d lookups each, %d of them with a swap during the request\n",
			res.lookups, float64(res.lookups)/res.wall.Seconds(), res.requests, requestSize, res.straddled) +
		fmt.Sprintf("swaps=%d (one every %.2f ms)\nmismatches=%d\ndata_races=%d\n", res.swaps, res.wall.Seconds()*1000/float64(max(res.swaps, 1)), res.mismatches, races) +
		fmt.Sprintf("goroutines before=%d after=%d (%d the moment the last reader was done) · peak_rss=%d MiB\n", before, after, atEnd, peakRSS()>>20)
	for _, e := range res.examples {
		text += "mismatch: " + e + "\n"
	}
	if _, err := io.WriteString(stdout, text); err != nil {
		return fmt.Errorf("racestress: %w", err)
	}
	dir := filepath.Join(o.out, "raw", "concurrency")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("racestress: %w", err)
	}
	path := filepath.Join(dir, time.Now().UTC().Format("2006-01-02")+"-racestress-local.txt")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil { //nolint:gosec // committed evidence
		return fmt.Errorf("racestress: %w", err)
	}
	if res.mismatches > 0 || races > 0 || after > before {
		return fmt.Errorf("racestress: %d mismatches, %d data races, %d goroutines left", res.mismatches, races, after-before)
	}
	return nil
}

// settledGoroutines returns the number of goroutines now, and again once it is
// down to want or a second has passed: WaitGroup.Wait returns when the last
// goroutine says it is done, a moment before it and others have exited.
func settledGoroutines(want int) (now, settled int) {
	now = runtime.NumGoroutine()
	settled = now
	for deadline := time.Now().Add(time.Second); settled > want && time.Now().Before(deadline); settled = runtime.NumGoroutine() {
		time.Sleep(time.Millisecond)
	}
	return now, settled
}
