package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/bench"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/querygen"
)

// runOracleBench checks structures against the oracle on a benchmark's own
// input, so that what is timed is what was checked. Half of the queries are the
// differential ones (change times included), a quarter each are the first saved
// queries of the headline and of the miss-heavy mix.
func runOracleBench(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	fs := flag.NewFlagSet("oracle-bench", flag.ContinueOnError)
	dir := fs.String("dir", benchDir(), "benchmark inputs (default $"+bench.EnvDir+", or "+defaultBenchDir+")")
	out := fs.String("out", "results", "results directory")
	size := fs.String("size", "28d", "input size")
	structs := fs.String("struct", "rr,b0p,b0map32,b0trie", "structures, comma-separated")
	n := fs.Int("n", 100_000, "queries")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 || *n < 4 {
		return errors.New("oracle-bench: unexpected arguments, or -n below 4")
	}
	days, err := bench.ParseSize(*size)
	if err != nil {
		return fmt.Errorf("oracle-bench: %w", err)
	}
	chosen, err := bench.Select(*structs)
	if err != nil {
		return fmt.Errorf("oracle-bench: %w", err)
	}
	in, err := bench.LoadStream(*dir, days)
	if err != nil {
		return fmt.Errorf("oracle-bench: %w", err)
	}
	const seed = 1
	qs, err := querygen.Differential(seed, in.Base, in.End, in.Changes, *n-2*(*n/4))
	if err != nil {
		return fmt.Errorf("oracle-bench: %w", err)
	}
	for _, mix := range []string{bench.MixHeadline, bench.MixMiss} {
		saved, _, err := bench.LoadQueries(*dir, mix, days)
		if err != nil {
			return fmt.Errorf("oracle-bench: %w", err)
		}
		qs = append(qs, saved[:min(*n/4, len(saved))]...)
	}
	iv := oracle.FromChanges(in.End, in.Changes)
	log.Info("oracle-bench", "intervals", len(iv), "queries", len(qs))
	answers, err := oracle.LookupBatch(ctx, iv, qs, runtime.GOMAXPROCS(0))
	if err != nil {
		return fmt.Errorf("oracle-bench: %w", err)
	}
	want := make([]bench.Answer, len(qs))
	found := 0
	for i, a := range answers {
		want[i] = bench.Answer{Prefix: a.Prefix, Origins: in.Sets[a.Set], Found: a.Found}
		if a.Found {
			found++
		}
	}

	var sb strings.Builder
	fmt.Fprintln(&sb, bench.Header())
	fmt.Fprintf(&sb, "oracle-bench · size=%s · window [%s, %s) · E=%d · n=%d (%d found): differential seed=%d, then saved headline and miss-heavy queries · compared: prefix, origins, found\n",
		bench.Size(days), rfc3339(in.Base), rfc3339(in.End), bench.Events(in), len(qs), found, seed)
	total := 0
	for _, s := range chosen {
		if !s.Exact || !s.Runs(days) {
			return fmt.Errorf("oracle-bench: %s does not run here", s.Name)
		}
		_, lookup, err := s.Build(in, true)
		if err != nil {
			return fmt.Errorf("oracle-bench: %s: %w", s.Name, err)
		}
		bad, first := bench.Check(want, lookup, qs)
		fmt.Fprintf(&sb, "local · struct=%s · n=%d · mismatches=%d\n", s.Name, len(qs), bad)
		if bad > 0 {
			fmt.Fprintf(&sb, "  first: %s\n", first)
		}
		total += bad
	}
	if _, err := io.WriteString(stdout, sb.String()); err != nil {
		return fmt.Errorf("oracle-bench: %w", err)
	}
	path := filepath.Join(*out, "raw", "oracle", fmt.Sprintf("%s-bench-%s-local.txt", time.Now().UTC().Format(time.DateOnly), bench.Size(days)))
	if err := writeEvidence(path, sb.String()); err != nil {
		return err
	}
	if total > 0 {
		return fmt.Errorf("oracle-bench: %d answers differ", total)
	}
	return nil
}
