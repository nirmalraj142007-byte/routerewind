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
	"slices"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/querygen"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

type oracleOpts struct {
	reduce     reduceOpts
	n, workers int
	seed       uint64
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
	fs.IntVar(&o.workers, "workers", 8, "oracle workers")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	switch {
	case fs.NArg() > 0:
		return o, fmt.Errorf("oracle: unexpected arguments: %v", fs.Args())
	case o.reduce.day == "":
		return o, errors.New("oracle: -day is required")
	case o.n < 1 || o.workers < 1:
		return o, errors.New("oracle: -n and -workers must be positive")
	}
	return o, nil
}

// runOracle checks the index of one real day against the oracle. Both are
// built from the same Changes; nothing else is shared.
func runOracle(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	o, err := parseOracleFlags(args)
	if err != nil {
		return err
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
	ix, err := index.Build(base, end, changes, sets)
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

	line := fmt.Sprintf("local · %s · day=%s · E=%d · P=%d · n=%d · seed=%d · mismatches=%d · oracle_wall=%s · index_wall=%s\n",
		res.CPU, o.reduce.day, len(ix.Ev), len(ix.Prefixes), len(qs), o.seed, mismatches,
		oracleWall.Round(time.Millisecond), indexWall.Round(time.Microsecond))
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
		return fmt.Errorf("oracle: %d of %d answers differ", mismatches, len(qs))
	}
	return nil
}

func sameAnswer(r index.Result, a oracle.Answer, sets [][]uint32) bool {
	return r.Found == a.Found && r.Prefix == a.Prefix && r.Since == a.Since && r.Until == a.End &&
		slices.Equal(r.Origins, sets[a.Set])
}
