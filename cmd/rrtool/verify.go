package main

// rrtool verify: check the current generation of a store before it is
// published (a local backfill, for instance).
//
//	rrtool verify -from-dir data/store -prefix prod -n 100000 -seed 1 -workers 8
//
// It loads the manifest's segment (CRC-32C and SHA-256 against the manifest),
// runs Validate, rebuilds the index from the segment's own events with
// index.Build and checks that it hashes the same, then answers n seeded
// differential queries (querygen.Differential) with the index and with the
// flat-scan oracle built from the same events, and counts mismatches. The
// events come from the persisted segment, so this checks what is published
// (the loader, the LPM table, the forest, Lookup) against the oracle; the
// reducer is checked separately by `rrtool oracle` on raw days.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/bench"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/manifest"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/querygen"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
	"github.com/nirmalraj142007-byte/routerewind/internal/segment"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

func runVerify(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fromDir := fs.String("from-dir", "data/store", "store root")
	prefix := fs.String("prefix", "prod", "environment prefix")
	n := fs.Int("n", 100_000, "number of queries")
	seed := fs.Uint64("seed", 1, "seed of the queries")
	workers := fs.Int("workers", 8, "oracle workers")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 || *n < 1 || *workers < 1 {
		return errors.New("verify: usage: rrtool verify [-from-dir DIR] [-prefix P] [-n N] [-seed S] [-workers W]")
	}
	st, err := store.NewDir(*fromDir)
	if err != nil {
		return err
	}
	m, _, err := manifest.Read(ctx, st, manifest.Name(*prefix))
	if err != nil {
		return fmt.Errorf("verify: %w", err)
	}
	if m.Current.Gen == 0 {
		return fmt.Errorf("verify: no generation under %q", *prefix)
	}
	b, err := readChecked(ctx, st, m.Current.Segment, m.Current.SegmentCRC)
	if err != nil {
		return err
	}
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != m.Current.SHA256 {
		return fmt.Errorf("verify: %s: SHA-256 does not match the manifest", m.Current.Segment)
	}
	ix, _, err := segment.Load(ctx, bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return fmt.Errorf("verify: %w", err)
	}
	if err := ix.Validate(); err != nil {
		return fmt.Errorf("verify: %w", err)
	}
	log.Info("segment loaded and valid", "gen", ix.Gen, "prefixes", len(ix.Prefixes), "events", len(ix.Ev))
	res, err := verifyIndex(ctx, ix, *n, *seed, *workers, stdout)
	if err != nil {
		return err
	}
	v4 := 0
	for id := range ix.Prefixes {
		if ix.Prefix(uint32(id)).Addr().Is4() { //nolint:gosec // id < MaxPrefixes
			v4++
		}
	}
	_, err = fmt.Fprintf(stdout, "%s\nlocal · gen=%d · window=%s..%s (%.2f days) · E=%d · P=%d (IPv4 %d) · sets=%d · gaps=%d · rebuild_sha256_equal=%v · validate=ok · n=%d · seed=%d · mismatches=%d · oracle_wall=%s · index_wall=%s\n",
		bench.Header(), ix.Gen, time.Unix(ix.Base, 0).UTC().Format(time.RFC3339), time.Unix(ix.End, 0).UTC().Format(time.RFC3339),
		float64(ix.End-ix.Base)/86400, len(ix.Ev), len(ix.Prefixes), v4, len(ix.SetOff)-1, len(ix.Gaps), res.rebuildEqual,
		*n, *seed, res.mismatches, res.oracleWall.Round(time.Millisecond), res.indexWall.Round(time.Microsecond))
	if err != nil {
		return err
	}
	if !res.rebuildEqual || res.mismatches != 0 {
		return fmt.Errorf("verify: rebuild equal %v, %d mismatches", res.rebuildEqual, res.mismatches)
	}
	return nil
}

type verifyResult struct {
	rebuildEqual          bool
	mismatches            int
	oracleWall, indexWall time.Duration
}

// verifyIndex rebuilds ix from its own events and checks n queries against
// the oracle; the first 10 mismatches are printed.
func verifyIndex(ctx context.Context, ix *index.Index, n int, seed uint64, workers int, stdout io.Writer) (verifyResult, error) {
	var res verifyResult
	sets := make([][]uint32, len(ix.SetOff)-1)
	for s := range sets {
		sets[s] = ix.ASNs[ix.SetOff[s]:ix.SetOff[s+1]]
	}
	changes := make([]reduce.Change, 0, len(ix.Ev))
	for id := range ix.Prefixes {
		p := ix.Prefix(uint32(id)) //nolint:gosec // id < MaxPrefixes
		for k := ix.Off[id]; k < ix.Off[id+1]; k++ {
			changes = append(changes, reduce.Change{
				T: uint32(ix.Base + int64(ix.Ev[k].T)), Prefix: p, Set: ix.Ev[k].Set, PeersSeen: ix.PeersSeen[k], //nolint:gosec // MRT times fit uint32
			})
		}
	}
	slices.SortStableFunc(changes, func(a, b reduce.Change) int { return cmp.Compare(a.T, b.T) })
	gaps := make([]index.Interval, len(ix.Gaps))
	for i, g := range ix.Gaps {
		gaps[i] = index.Interval{Start: uint32(ix.Base) + g.Start, End: uint32(ix.Base) + g.End} //nolint:gosec // MRT times fit uint32
	}
	re, err := index.Build(ix.Base, ix.End, changes, sets, gaps)
	if err != nil {
		return res, fmt.Errorf("verify: rebuild: %w", err)
	}
	res.rebuildEqual = re.SHA256() == ix.SHA256()

	qs, err := querygen.Differential(seed, ix.Base, ix.End, changes, n)
	if err != nil {
		return res, fmt.Errorf("verify: %w", err)
	}
	iv := oracle.FromChanges(ix.End, changes)
	began := time.Now()
	want, err := oracle.LookupBatch(ctx, iv, qs, workers)
	if err != nil {
		return res, fmt.Errorf("verify: %w", err)
	}
	res.oracleWall = time.Since(began)
	got := make([]index.Result, len(qs))
	errs := make([]error, len(qs))
	began = time.Now()
	for i, q := range qs {
		got[i], errs[i] = ix.Lookup(q.IP, q.T)
	}
	res.indexWall = time.Since(began)
	for i, q := range qs {
		// The oracle does not know coverage gaps; compare the rest.
		got[i].Gap = false
		if errs[i] == nil && sameAnswer(got[i], want[i], sets) {
			continue
		}
		if res.mismatches++; res.mismatches <= 10 {
			if _, err := fmt.Fprintf(stdout, "mismatch: %s at %d: index %+v (err %v), oracle %+v\n", q.IP, q.T, got[i], errs[i], want[i]); err != nil {
				return res, fmt.Errorf("verify: %w", err)
			}
		}
	}
	return res, nil
}
