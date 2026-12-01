package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

type reduceOpts struct {
	root, collector, day, peersPath string
}

func parseReduceFlags(args []string) (reduceOpts, error) {
	var o reduceOpts
	fs := flag.NewFlagSet("reduce", flag.ContinueOnError)
	fs.StringVar(&o.root, "root", "data/raw", "raw data root")
	fs.StringVar(&o.collector, "collector", "route-views2", "RouteViews collector")
	fs.StringVar(&o.day, "day", "", "day to reduce, YYYY-MM-DD (UTC; required)")
	fs.StringVar(&o.peersPath, "peers", "data/peers.json", "path to peers JSON file")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("reduce: unexpected arguments: %v", fs.Args())
	}
	if o.day == "" {
		return o, errors.New("reduce: -day is required")
	}
	return o, nil
}

type reduceEvent struct {
	u       mrt.Update
	s       mrt.StateChange
	isState bool
}

type decodedReduceFile struct {
	events []reduceEvent
	st     mrt.Stats
	err    error
}

func loadPeers(path string) ([]mrt.PeerKey, error) {
	b, err := os.ReadFile(path) //nolint:gosec // operator-supplied peers config path
	if err != nil {
		return nil, fmt.Errorf("reduce: read peers: %w", err)
	}
	var pj []peerJSON
	if err := json.Unmarshal(b, &pj); err != nil {
		return nil, fmt.Errorf("reduce: parse peers: %w", err)
	}
	peers := make([]mrt.PeerKey, 0, len(pj))
	for _, p := range pj {
		addr, err := netip.ParseAddr(p.Addr)
		if err != nil {
			return nil, fmt.Errorf("reduce: invalid peer addr %q: %w", p.Addr, err)
		}
		peers = append(peers, mrt.PeerKey{Addr: addr, ASN: p.ASN})
	}
	return peers, nil
}

func decodeReduceFile(ctx context.Context, path string, peerSet map[mrt.PeerKey]bool) decodedReduceFile {
	var df decodedReduceFile
	rc, err := mrt.Open(path)
	if err != nil {
		df.err = err
		return df
	}
	defer func() { _ = rc.Close() }() // read-only
	df.st, df.err = mrt.ReadUpdates(ctx, rc,
		func(u mrt.Update) error {
			if peerSet[u.Peer] {
				df.events = append(df.events, reduceEvent{u: u})
			}
			return nil
		},
		func(s mrt.StateChange) error {
			if peerSet[s.Peer] {
				df.events = append(df.events, reduceEvent{s: s, isState: true})
			}
			return nil
		},
	)
	return df
}

func runReduce(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	o, err := parseReduceFlags(args)
	if err != nil {
		return err
	}
	day, err := time.Parse("2006-01-02", o.day)
	if err != nil {
		return fmt.Errorf("reduce: -day: %w", err)
	}
	day = day.UTC()

	peers, err := loadPeers(o.peersPath)
	if err != nil {
		return err
	}
	peerSet := make(map[mrt.PeerKey]bool, len(peers))
	for _, p := range peers {
		peerSet[p] = true
	}

	updFiles, updMissing := listFiles(o.root, o.collector, "updates", "UPDATES", day, day.Add(24*time.Hour), 15*time.Minute)
	if len(updFiles) == 0 {
		return fmt.Errorf("reduce: no update files found for %s on %s under %s", o.collector, o.day, o.root)
	}
	if len(updMissing) > 0 {
		log.Warn("missing update files", "count", len(updMissing))
	}

	in := reduce.NewInterner()
	changes := 0
	counts := make(map[netip.Prefix]int)
	red, err := reduce.New(peers, in, func(c reduce.Change) {
		changes++
		counts[c.Prefix]++
	})
	if err != nil {
		return err
	}

	sessionResets := 0
	workers := min(runtime.GOMAXPROCS(0), maxUpdateWorkers)
	g, gctx := errgroup.WithContext(ctx)
	sem := make(chan struct{}, workers)
	res := make([]chan decodedReduceFile, len(updFiles))
	for i := range res {
		res[i] = make(chan decodedReduceFile, 1)
	}

	g.Go(func() error {
		for i, f := range updFiles {
			select {
			case sem <- struct{}{}:
			case <-gctx.Done():
				return gctx.Err()
			}
			g.Go(func() error {
				res[i] <- decodeReduceFile(gctx, f.path, peerSet)
				return nil
			})
		}
		return nil
	})

	g.Go(func() error {
		for i, f := range updFiles {
			var df decodedReduceFile
			select {
			case df = <-res[i]:
			case <-gctx.Done():
				return gctx.Err()
			}
			<-sem
			if df.err != nil {
				if gctx.Err() != nil {
					return gctx.Err()
				}
				if errors.Is(df.err, mrt.ErrTruncated) {
					log.Warn("truncated update file", "file", f.Name, "err", df.err)
				} else {
					return fmt.Errorf("reduce: %s: %w", f.Name, df.err)
				}
			}
			if df.st.Errors > 0 || df.st.Skipped > 0 {
				log.Debug("file decode stats", "file", f.Name, "errors", df.st.Errors, "skipped", df.st.Skipped)
			}
			for _, ev := range df.events {
				if ev.isState {
					if ev.s.Old == mrt.StateEstablished && ev.s.New != mrt.StateEstablished {
						sessionResets++
					}
					red.ApplyState(ev.s)
					continue
				}
				red.ApplyUpdate(ev.u)
			}
		}
		return nil
	})

	if err := g.Wait(); err != nil {
		return fmt.Errorf("reduce: %w", err)
	}

	prefixes := red.Prefixes()
	type pfxCount struct {
		prefix  netip.Prefix
		changes int
	}
	top := make([]pfxCount, 0, len(prefixes))
	for _, p := range prefixes {
		if n := counts[p]; n > 0 {
			top = append(top, pfxCount{prefix: p, changes: n})
		}
	}
	slices.SortFunc(top, func(a, b pfxCount) int {
		if a.changes != b.changes {
			return b.changes - a.changes
		}
		if c := a.prefix.Addr().Compare(b.prefix.Addr()); c != 0 {
			return c
		}
		return a.prefix.Bits() - b.prefix.Bits()
	})
	if len(top) > 5 {
		top = top[:5]
	}

	if _, err := fmt.Fprintf(stdout, "reduce: %s %s (%d peers, %d files) [cold start, no RIB init: inflated by initial announcements]\n",
		o.collector, o.day, len(peers), len(updFiles)); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "changes emitted:   %d\n", changes); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "distinct prefixes: %d\n", len(prefixes)); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "interned sets:     %d\n", in.Len()); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "session resets:    %d\n", sessionResets); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(stdout, "top 5 prefixes by changes:"); err != nil {
		return err
	}
	for i, pc := range top {
		if _, err := fmt.Fprintf(stdout, "  %d. %s (%d)\n", i+1, pc.prefix, pc.changes); err != nil {
			return err
		}
	}
	return nil
}
