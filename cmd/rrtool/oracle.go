package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/bench"
	"github.com/nirmalraj142007-byte/routerewind/internal/baseline"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/querygen"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

type oracleOpts struct {
	reduce     reduceOpts
	n, workers int
	seed       uint64
	// segmentDir, when set, checks the segment of that store's current
	// generation (under prefix) against the day's answers instead of the
	// day's own index and the baselines (segcheck.go).
	segmentDir, prefix string
	align              string // ingest or stream, see reduceOpts.betweenFiles

	// size, when set, makes this a release run (release.go) over days windows
	// of that size in the lock file's window, instead of one -day.
	size, window, lock string
	days, decoders     int
	resume             bool // skip the windows the raw file already has
}

func parseOracleFlags(args []string) (oracleOpts, error) {
	o := oracleOpts{reduce: reduceOpts{initRIB: true, resync: true}}
	fs := flag.NewFlagSet("oracle", flag.ContinueOnError)
	fs.StringVar(&o.reduce.root, "root", "data/raw", "raw data root")
	fs.StringVar(&o.reduce.collector, "collector", "route-views2", "RouteViews collector")
	fs.StringVar(&o.reduce.day, "day", "", "day to check, YYYY-MM-DD (UTC; required)")
	fs.StringVar(&o.reduce.peersPath, "peers", "data/peers.json", "path to peers JSON file")
	fs.StringVar(&o.reduce.out, "out", "results", "results directory")
	fs.IntVar(&o.n, "n", 100_000, "number of queries")
	fs.Uint64Var(&o.seed, "seed", 1, "seed of the queries")
	fs.IntVar(&o.workers, "workers", 8, "oracle workers (release runs: all CPUs unless set)")
	fs.StringVar(&o.size, "size", "", "release run: window size, e.g. 28d or 1d, taken from the lock file's window (no -day)")
	fs.IntVar(&o.days, "days", 1, "release run: how many distinct days, with -size 1d")
	fs.StringVar(&o.window, "window", "pinned", "release run: window of the lock file")
	fs.StringVar(&o.lock, "lock", "data/lock.json", "release run: lock file")
	fs.IntVar(&o.decoders, "decoders", 4, "release run: table dumps decoded at once; 0 decodes in line with the reducer")
	fs.BoolVar(&o.resume, "resume", false, "release run: skip a window the raw file already has from the same commit, n, seed and alignment")
	fs.StringVar(&o.segmentDir, "segment-dir", "", "check this store's current segment against the day instead (see segcheck.go)")
	fs.StringVar(&o.prefix, "prefix", "prod", "environment prefix of -segment-dir")
	fs.StringVar(&o.align, "align", "", "dump alignment of the reduction: ingest (between files, sealed; the default with -segment-dir and -size) or stream (inside the record stream; the default otherwise)")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if o.align == "" {
		o.align = "stream"
		if o.segmentDir != "" || o.size != "" {
			o.align = "ingest"
		}
	}
	o.reduce.betweenFiles = o.align == "ingest"
	if o.size != "" {
		set := false
		fs.Visit(func(f *flag.Flag) { set = set || f.Name == "workers" })
		if !set {
			o.workers = runtime.GOMAXPROCS(0)
		}
		switch {
		case o.reduce.day != "" || o.segmentDir != "":
			return o, errors.New("oracle: -size does not go with -day or -segment-dir")
		case o.decoders < 0:
			return o, errors.New("oracle: -decoders must not be negative")
		}
	}
	switch {
	case o.align != "ingest" && o.align != "stream":
		return o, fmt.Errorf("oracle: -align %q: want ingest or stream", o.align)
	case fs.NArg() > 0:
		return o, fmt.Errorf("oracle: unexpected arguments: %v", fs.Args())
	case o.reduce.day == "" && o.size == "":
		return o, errors.New("oracle: -day is required")
	case o.n < 1 || o.workers < 1:
		return o, errors.New("oracle: -n and -workers must be positive")
	}
	return o, nil
}

// runOracle checks the index of one real day against the oracle, then B0',
// B0-map32, B0-trie, B2b (k = 1,000 and 10,000) and B2 against the same answers. All are built
// from the same Changes; nothing else is shared.
func runOracle(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	o, err := parseOracleFlags(args)
	if err != nil {
		return err
	}
	if o.size != "" {
		return runOracleRelease(ctx, o, stdout, log)
	}
	day, err := time.Parse("2006-01-02", o.reduce.day)
	if err != nil {
		return fmt.Errorf("oracle: -day: %w", err)
	}
	peers, err := loadPeers(o.reduce.peersPath)
	if err != nil {
		return err
	}
	var changes []reduce.Change
	res, in, err := reduceDay(ctx, o.reduce, day.UTC(), peers, func(c reduce.Change) { changes = append(changes, c) }, log)
	if err != nil {
		return err
	}
	sets := make([][]uint32, in.Len())
	for i := range sets {
		sets[i] = in.Set(uint32(i)) //nolint:gosec // set ids are uint32
	}
	base, end := res.start.Unix(), res.end.Unix()
	ix, err := index.Build(base, end, changes, sets, nil)
	if err != nil {
		return fmt.Errorf("oracle: %w", err)
	}
	log.Info("index built", "events", len(ix.Ev), "prefixes", len(ix.Prefixes), "sets", len(sets))
	qs, err := querygen.Differential(o.seed, base, end, changes, o.n)
	if err != nil {
		return fmt.Errorf("oracle: %w", err)
	}
	iv := oracle.FromChanges(end, changes)
	log.Info("oracle built", "intervals", len(iv), "queries", len(qs))

	began := time.Now()
	want, err := oracle.LookupBatch(ctx, iv, qs, o.workers)
	if err != nil {
		return err
	}
	oracleWall := time.Since(began)
	if o.segmentDir != "" {
		ix = nil // the day's own index is not needed
		return checkSegmentDay(ctx, o, qs, want, sets, base, end, res.CPU, stdout, log)
	}

	got := make([]index.Result, len(qs))
	errs := make([]error, len(qs))
	began = time.Now()
	for i, q := range qs {
		got[i], errs[i] = ix.Lookup(q.IP, q.T)
	}
	indexWall := time.Since(began)

	mismatches := 0
	for i, q := range qs {
		if errs[i] == nil && sameAnswer(got[i], want[i], sets) {
			continue
		}
		if mismatches++; mismatches <= 10 {
			if _, err := fmt.Fprintf(stdout, "mismatch: %s at %d: index %+v (err %v), oracle %+v origins %v\n",
				q.IP, q.T, got[i], errs[i], want[i], sets[want[i].Set]); err != nil {
				return fmt.Errorf("oracle: %w", err)
			}
		}
	}

	line := bench.Header() + "\n" + fmt.Sprintf("local · %s · day=%s · E=%d · P=%d · n=%d · seed=%d · mismatches=%d · oracle_wall=%s · index_wall=%s\n",
		res.CPU, o.reduce.day, len(ix.Ev), len(ix.Prefixes), len(qs), o.seed, mismatches,
		oracleWall.Round(time.Millisecond), indexWall.Round(time.Microsecond))

	// The baselines against the same oracle answers (FAIRNESS item 11).
	type answerer interface {
		Lookup(ip netip.Addr, t int64) (oracle.Answer, error)
		Origins(set uint32) []uint32
	}
	baselines := []struct {
		name  string
		build func() (answerer, error)
	}{
		{"B0'", func() (answerer, error) { return baseline.NewMapSlices(base, end, changes, sets), nil }},
		{"B0-map32", func() (answerer, error) { return baseline.NewMap32(base, end, changes, sets), nil }},
		{"B0-trie", func() (answerer, error) { return baseline.NewTrie(base, end, changes, sets), nil }},
		{"B2b k=1000", func() (answerer, error) { return baseline.NewCheckpoint(base, end, changes, sets, 1_000), nil }},
		{"B2b k=10000", func() (answerer, error) { return baseline.NewCheckpoint(base, end, changes, sets, 10_000), nil }},
		{"B2", func() (answerer, error) { return baseline.NewPerEvent(base, end, changes, sets, 0) }},
	}
	for _, bl := range baselines {
		a, err := bl.build()
		if errors.Is(err, baseline.ErrOverBudget) {
			line += fmt.Sprintf("local · struct=%s · not checked: %v\n", bl.name, err)
			continue
		}
		if err != nil {
			return fmt.Errorf("oracle: %s: %w", bl.name, err)
		}
		bad := 0
		began := time.Now()
		for i, q := range qs {
			got, err := a.Lookup(q.IP, q.T)
			w := want[i]
			w.PeersSeen = 0 // the baselines answer the origins, not how many peers saw them
			if err == nil && got == w && slices.Equal(a.Origins(got.Set), sets[w.Set]) {
				continue
			}
			if bad++; bad <= 10 {
				if _, err := fmt.Fprintf(stdout, "mismatch: %s: %s at %d: got %+v (err %v), oracle %+v\n", bl.name, q.IP, q.T, got, err, want[i]); err != nil {
					return fmt.Errorf("oracle: %w", err)
				}
			}
		}
		line += fmt.Sprintf("local · struct=%s · n=%d · seed=%d · mismatches=%d · wall=%s\n", bl.name, len(qs), o.seed, bad, time.Since(began).Round(time.Microsecond))
		mismatches += bad
	}
	if _, err := io.WriteString(stdout, line); err != nil {
		return fmt.Errorf("oracle: %w", err)
	}
	dir := filepath.Join(o.reduce.out, "raw", "oracle")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("oracle: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, o.reduce.day+"-local.txt"), []byte(line), 0o644); err != nil { //nolint:gosec // committed evidence
		return fmt.Errorf("oracle: %w", err)
	}
	if mismatches > 0 {
		return fmt.Errorf("oracle: %d answers differ", mismatches)
	}
	return nil
}

func sameAnswer(r index.Result, a oracle.Answer, sets [][]uint32) bool {
	return r.Found == a.Found && r.Prefix == a.Prefix && r.Since == a.Since && r.Until == a.End &&
		r.PeersSeen == a.PeersSeen && slices.Equal(r.Origins, sets[a.Set])
}
