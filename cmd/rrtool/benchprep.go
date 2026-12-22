package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/bench"
	"github.com/nirmalraj142007-byte/routerewind/internal/baseline"
	"github.com/nirmalraj142007-byte/routerewind/internal/fetch"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/querygen"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

type benchprepOpts struct {
	reduce    reduceOpts
	lock      string
	from, out string
	sizes     []int
	n         int
	seed      int64
	force     bool
	derive    string
}

func parseBenchprepFlags(args []string) (benchprepOpts, error) {
	o := benchprepOpts{reduce: reduceOpts{initRIB: true, resync: true}}
	fs := flag.NewFlagSet("benchprep", flag.ContinueOnError)
	fs.StringVar(&o.reduce.root, "root", "data/raw", "raw data root")
	fs.StringVar(&o.reduce.collector, "collector", "route-views2", "RouteViews collector")
	fs.StringVar(&o.reduce.peersPath, "peers", "data/peers.json", "path to peers JSON file")
	fs.StringVar(&o.lock, "lock", "data/lock.json", "lock file whose pinned window gives the default -from")
	fs.StringVar(&o.from, "from", "", "first day, YYYY-MM-DD (default: the pinned window's first day)")
	sizes := fs.String("sizes", "1,3,7", "sizes in days, comma-separated; each is the first N days from -from")
	fs.StringVar(&o.out, "out", os.Getenv(bench.EnvDir), "output directory (default $"+bench.EnvDir+")")
	fs.IntVar(&o.n, "n", bench.Queries, "queries per mix and size")
	fs.Int64Var(&o.seed, "seed", bench.Seed, "query seed")
	fs.BoolVar(&o.force, "force", false, "rebuild inputs that exist")
	fs.StringVar(&o.derive, "derive-from", "", "<dir>:<days> of a larger saved input; missing sizes are cut from it (bench.Truncate) instead of reduced from the raw files")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	var err error
	switch {
	case fs.NArg() > 0:
		return o, fmt.Errorf("benchprep: unexpected arguments: %v", fs.Args())
	case o.out == "":
		return o, fmt.Errorf("benchprep: -out or $%s is required", bench.EnvDir)
	case o.n < 1:
		return o, errors.New("benchprep: -n must be positive")
	}
	if o.sizes, err = bench.ParseSizes(*sizes); err != nil {
		return o, fmt.Errorf("benchprep: %w", err)
	}
	return o, nil
}

// runBenchprep writes, for each size, the benchmark input every structure is
// built from (the reduced Change stream of the first N days, its set table,
// and B3's daily snapshots from the same dumps and peers) and the saved query
// files of both mixes. A size whose files are all present is kept; a size
// whose raw files are not all downloaded is skipped and says so.
func runBenchprep(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	o, err := parseBenchprepFlags(args)
	if err != nil {
		return err
	}
	if o.from == "" {
		l, err := fetch.ReadLock(o.lock)
		if err != nil {
			return fmt.Errorf("benchprep: %w", err)
		}
		w, ok := l.Windows["pinned"]
		if !ok {
			return fmt.Errorf("benchprep: %s has no pinned window", o.lock)
		}
		o.from = w.From.UTC().Format("2006-01-02")
	}
	from, err := time.Parse("2006-01-02", o.from)
	if err != nil {
		return fmt.Errorf("benchprep: -from: %w", err)
	}
	peers, err := loadPeers(o.reduce.peersPath)
	if err != nil {
		return err
	}
	for _, days := range o.sizes {
		line, err := benchprepSize(ctx, o, from.UTC(), days, peers, log)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintln(stdout, line); err != nil {
			return fmt.Errorf("benchprep: %w", err)
		}
	}
	return nil
}

func exists(paths ...string) bool {
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			return false
		}
	}
	return true
}

func benchprepSize(ctx context.Context, o benchprepOpts, from time.Time, days int, peers []mrt.PeerKey, log *slog.Logger) (string, error) {
	size := bench.Size(days)
	inPath := bench.InputPath(o.out, days)
	qPath, mPath := bench.QueryPath(o.out, bench.MixHeadline, days), bench.QueryPath(o.out, bench.MixMiss, days)
	if !o.force && exists(inPath, qPath, mPath) {
		return fmt.Sprintf("size=%s: inputs present in %s, kept (-force rebuilds)", size, o.out), nil
	}
	if o.derive != "" {
		return benchprepDerive(o, from, days)
	}
	end := from.AddDate(0, 0, days)
	_, missU := listFiles(o.reduce.root, o.reduce.collector, "updates", "UPDATES", from, end, 15*time.Minute)
	_, missR := listFiles(o.reduce.root, o.reduce.collector, "rib", "RIBS", from, end, 2*time.Hour)
	if n := len(missU) + len(missR); n > 0 {
		first := slices.Concat(missU, missR)[0]
		return fmt.Sprintf("size=%s: skipped, no input written: %d of %d update files and %d of %d RIBs for %s..%s are not under %s (first missing: %s)",
			size, len(missU), days*updatesPerDay, len(missR), days*12, from.Format("2006-01-02"), end.Add(-time.Second).Format("2006-01-02"),
			o.reduce.root, first), nil
	}

	// The dumps the reducer reads, with their B3 sizes.
	var sizes []baseline.DumpSize
	dumpFile := make(map[int64]fileRef)
	ro := o.reduce
	ro.day = from.Format("2006-01-02")
	ro.dumpTap = func(f fileRef, d reduce.Dump) reduce.Dump {
		return func(yield func(mrt.RIBEntry) error) error {
			sb := baseline.NewSnapshotBuilder(peers)
			err := d(func(e mrt.RIBEntry) error {
				sb.Add(e)
				return yield(e)
			})
			if err == nil {
				sizes = append(sizes, baseline.DumpSize{At: f.T.Unix(), Prefixes: sb.Len()})
				dumpFile[f.T.Unix()] = f
			}
			return err
		}
	}
	var changes []reduce.Change
	res, in, err := reduceWindow(ctx, ro, from, end, peers, func(c reduce.Change) { changes = append(changes, c) }, log)
	if err != nil {
		return "", err
	}

	input := &bench.Input{
		Days: days, From: ro.day, Collector: o.reduce.collector, Peers: len(peers),
		Base: res.start.Unix(), End: res.end.Unix(), Changes: changes,
	}
	for _, at := range baseline.ChooseDaily(sizes) {
		f := dumpFile[at]
		sb := baseline.NewSnapshotBuilder(peers)
		if err := ribDump(ctx, f.path)(func(e mrt.RIBEntry) error { sb.Add(e); return nil }); err != nil {
			return "", fmt.Errorf("benchprep: B3 dump %s: %w", f.Name, err)
		}
		ps, ss := sb.Table(in) // interns into the stream's interner
		input.Daily = append(input.Daily, bench.Snapshot{At: at, Dump: f.Name, Prefixes: ps, Sets: ss})
		log.Info("B3 daily snapshot", "dump", f.Name, "prefixes", len(ps))
	}
	input.Sets = make([][]uint32, in.Len())
	for i := range input.Sets {
		input.Sets[i] = in.Set(uint32(i)) //nolint:gosec // set ids are uint32
	}

	line, err := saveInput(o, input)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s; reduced from raw files, baseline %d, B3 daily dumps=%d of %d", line, res.Baseline, len(input.Daily), len(sizes)), nil
}

// benchprepDerive cuts a size from a larger one's saved input.
func benchprepDerive(o benchprepOpts, from time.Time, days int) (string, error) {
	dir, size, ok := strings.Cut(o.derive, ":")
	if !ok {
		return "", fmt.Errorf("benchprep: -derive-from %q: want <dir>:<days>", o.derive)
	}
	have, err := bench.ParseSize(size)
	if err != nil {
		return "", fmt.Errorf("benchprep: -derive-from: %w", err)
	}
	in, err := bench.Load(dir, have)
	if err != nil {
		return "", fmt.Errorf("benchprep: %w", err)
	}
	if in.Base != from.Unix() || in.Collector != o.reduce.collector {
		return "", fmt.Errorf("benchprep: %s starts on %s (%s), not %s (%s)", bench.InputPath(dir, have), in.From, in.Collector, o.from, o.reduce.collector)
	}
	if in, err = bench.Truncate(in, days); err != nil {
		return "", fmt.Errorf("benchprep: %w", err)
	}
	line, err := saveInput(o, in)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s; cut from %s", line, bench.InputPath(dir, have)), nil
}

// saveInput writes an input and the query files generated from its index.
func saveInput(o benchprepOpts, input *bench.Input) (string, error) {
	qPath, mPath := bench.QueryPath(o.out, bench.MixHeadline, input.Days), bench.QueryPath(o.out, bench.MixMiss, input.Days)
	ix, err := index.Build(input.Base, input.End, input.Changes, input.Sets, nil)
	if err != nil {
		return "", fmt.Errorf("benchprep: %w", err)
	}
	qs := querygen.Generate(ix, o.seed, o.n)
	ms := querygen.GenerateMisses(ix, o.seed, o.n)
	if err := errors.Join(bench.Save(bench.InputPath(o.out, input.Days), input), querygen.Save(qPath, qs, o.seed), querygen.Save(mPath, ms, o.seed)); err != nil {
		return "", fmt.Errorf("benchprep: %w", err)
	}
	return fmt.Sprintf("size=%s: [%s, %s) changes=%d E=%d P=%d sets=%d daily snapshots=%d; queries %s and %s: n=%d seed=%d",
		bench.Size(input.Days), time.Unix(input.Base, 0).UTC().Format(time.RFC3339), time.Unix(input.End, 0).UTC().Format(time.RFC3339),
		len(input.Changes), len(ix.Ev), len(ix.Prefixes), len(input.Sets), len(input.Daily), qPath, mPath, o.n, o.seed), nil
}
