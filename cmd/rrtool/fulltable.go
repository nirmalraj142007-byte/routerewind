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
	"sort"
	"strings"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/bench"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
)

// runFullTable times rebuilding the whole routing table at the window's
// midpoint from the index: the price of DDR-1 (W18). Per-prefix timelines
// make "one address at t" cheap and "every prefix at t" a scan of all P
// prefixes with a binary search in each, O(P log m).
func runFullTable(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	fs := flag.NewFlagSet("fulltable", flag.ContinueOnError)
	dir := fs.String("dir", benchDir(), "benchmark inputs (default $"+bench.EnvDir+", or "+defaultBenchDir+")")
	out := fs.String("out", "results", "results directory")
	size := fs.String("size", "28d", "input size")
	runs := fs.Int("runs", 10, "timed runs")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 || *runs < 1 {
		return errors.New("fulltable: unexpected arguments, or -runs below 1")
	}
	days, err := bench.ParseSize(*size)
	if err != nil {
		return fmt.Errorf("fulltable: %w", err)
	}
	in, err := bench.LoadStream(*dir, days)
	if err != nil {
		return fmt.Errorf("fulltable: %w", err)
	}
	ix, err := index.Build(in.Base, in.End, in.Changes, in.Sets, nil)
	if err != nil {
		return fmt.Errorf("fulltable: %w", err)
	}
	peers, collector := in.Peers, in.Collector
	in = nil //nolint:ineffassign,wastedassign // frees the change stream before timing

	at := ix.Base + (ix.End-ix.Base)/2
	rel := uint32(at - ix.Base) //nolint:gosec // inside the window
	table := make([]uint32, len(ix.Prefixes))
	want, wantN := tableByScan(ix, rel)
	var ms []float64
	n := 0
	for i := range *runs {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("fulltable: %w", err)
		}
		clear(table)
		start := time.Now()
		n = tableAt(ix, rel, table)
		ms = append(ms, float64(time.Since(start).Nanoseconds())/1e6)
		if n != wantN || !slices.Equal(table, want) {
			return fmt.Errorf("fulltable: run %d differs from the linear scan of every timeline", i+1)
		}
	}
	order := make([]string, len(ms))
	for i, v := range ms {
		order[i] = fmt.Sprintf("%.2f", v)
	}
	slices.Sort(ms)
	med := (ms[(len(ms)-1)/2] + ms[len(ms)/2]) / 2
	p, e := len(ix.Prefixes), len(ix.Ev)

	var b strings.Builder
	fmt.Fprintln(&b, bench.Header())
	fmt.Fprintf(&b, "fulltable · size=%s · window [%s, %s) · collector %s · %d peers · P=%d prefixes · E=%d events\n",
		bench.Size(days), rfc3339(ix.Base), rfc3339(ix.End), collector, peers, p, e)
	fmt.Fprintf(&b, "whole table at the window midpoint %s: median %.2f ms of %d runs (min %.2f, max %.2f), %.1f ns per prefix\n",
		rfc3339(at), med, len(ms), ms[0], ms[len(ms)-1], med*1e6/float64(p))
	fmt.Fprintf(&b, "announced at that time: %d of %d prefixes\n", n, p)
	fmt.Fprintf(&b, "runs in order, ms: %s\n", strings.Join(order, " "))
	fmt.Fprintf(&b, "method: one goroutine; for every prefix, binary-search its timeline for the last event at or before t and write its origin-set id (0 = withdrawn or not yet seen) into a preallocated array of P ids; ids resolve to prefixes and ASNs through the index's arrays. Each run's array is compared, untimed, with a linear scan of every timeline.\n")
	fmt.Fprintf(&b, "why: DDR-1 keeps one timeline per prefix, so a whole table at t costs O(P log m) (W18). A point lookup does not do this.\n")
	if _, err := io.WriteString(stdout, b.String()); err != nil {
		return fmt.Errorf("fulltable: %w", err)
	}
	log.Info("fulltable", "median_ms", med)
	return writeEvidence(filepath.Join(*out, "raw", "bench", time.Now().UTC().Format(time.DateOnly)+"-fulltable-local.txt"), b.String())
}

// tableAt writes every prefix's origin-set id at rel (seconds since Base)
// into table, by prefix id, and returns how many are announced.
func tableAt(ix *index.Index, rel uint32, table []uint32) (announced int) {
	for id := range table {
		ev := ix.Ev[ix.Off[id]:ix.Off[id+1]]
		i := sort.Search(len(ev), func(i int) bool { return ev[i].T > rel })
		if i == 0 {
			continue
		}
		if table[id] = ev[i-1].Set; table[id] != 0 {
			announced++
		}
	}
	return announced
}

// tableByScan is tableAt by reading every event.
func tableByScan(ix *index.Index, rel uint32) (table []uint32, announced int) {
	table = make([]uint32, len(ix.Prefixes))
	for id := range table {
		for _, e := range ix.Ev[ix.Off[id]:ix.Off[id+1]] {
			if e.T <= rel {
				table[id] = e.Set
			}
		}
		if table[id] != 0 {
			announced++
		}
	}
	return table, announced
}

func rfc3339(t int64) string { return time.Unix(t, 0).UTC().Format(time.RFC3339) }

func writeEvidence(path, text string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("results: %w", err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil { //nolint:gosec // committed evidence
		return fmt.Errorf("results: %w", err)
	}
	return nil
}
