package main

import (
	"context"
	"fmt"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// Decoding dominates a long reduction (bzip2 above all), so prefetchReduce
// decodes table dumps and update files ahead of the reducer on several
// goroutines. The reducer still gets every record in the same order, on one
// goroutine, so what it computes does not depend on the number of workers.

// ordered runs load(0..n-1) on several goroutines and hands the results out in
// index order. At most ahead results are loaded or loading and not yet taken.
type ordered[T any] struct {
	results []chan T // each of capacity 1
	tokens  chan struct{}
	next    int // the index take returns next
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

func startOrdered[T any](ctx context.Context, n, workers, ahead int, load func(ctx context.Context, i int) T) *ordered[T] {
	ctx, cancel := context.WithCancel(ctx) //nolint:gosec // cancel is called by stop
	p := &ordered[T]{results: make([]chan T, n), tokens: make(chan struct{}, ahead), cancel: cancel}
	for i := range p.results {
		p.results[i] = make(chan T, 1)
	}
	var claimed atomic.Int64
	for range workers {
		p.wg.Go(func() {
			for {
				select {
				case p.tokens <- struct{}{}:
				case <-ctx.Done():
					return
				}
				i := int(claimed.Add(1)) - 1
				if i >= n || ctx.Err() != nil {
					return
				}
				p.results[i] <- load(ctx, i)
			}
		})
	}
	return p
}

// take returns the next result, waiting for it.
func (p *ordered[T]) take(ctx context.Context) (T, error) {
	var zero T
	if p.next >= len(p.results) {
		return zero, fmt.Errorf("prefetch: more than %d items taken", len(p.results))
	}
	select {
	case v := <-p.results[p.next]:
		p.next++
		<-p.tokens
		return v, nil
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

// stop cancels the loads and waits for the workers.
func (p *ordered[T]) stop() {
	p.cancel()
	p.wg.Wait()
}

// packedDump is the listed peers' part of one table dump: entries
// ends[i-1]..ends[i] belong to prefixes[i].
type packedDump struct {
	path     string
	prefixes []netip.Prefix
	ends     []uint32
	slots    []uint8 // index of the peer in the peers list
	origins  []uint32
	err      error // the dump did not load; nothing else is set
}

func packDump(ctx context.Context, path string, slot map[mrt.PeerKey]int, sizeHint int) packedDump {
	d := packedDump{path: path, slots: make([]uint8, 0, sizeHint), origins: make([]uint32, 0, sizeHint)}
	err := ribDump(ctx, path)(func(e mrt.RIBEntry) error {
		s, ok := slot[e.Peer]
		if !ok || !e.Prefix.IsValid() || e.Origin == 0 {
			return nil // as the reducer does
		}
		if len(d.prefixes) == 0 || d.prefixes[len(d.prefixes)-1] != e.Prefix {
			d.prefixes = append(d.prefixes, e.Prefix)
			d.ends = append(d.ends, uint32(len(d.slots))) //nolint:gosec // far below 2^32
		}
		d.slots = append(d.slots, uint8(s)) //nolint:gosec // below reduce.MaxPeers
		d.origins = append(d.origins, e.Origin)
		d.ends[len(d.ends)-1] = uint32(len(d.slots)) //nolint:gosec // far below 2^32
		return nil
	})
	if err != nil {
		return packedDump{path: path, err: err}
	}
	return d
}

// dump replays the packed entries as the reducer's table dump.
func (d packedDump) dump(peers []mrt.PeerKey) reduce.Dump {
	return func(yield func(mrt.RIBEntry) error) error {
		if d.err != nil {
			return d.err
		}
		at := uint32(0)
		for i, p := range d.prefixes {
			for ; at < d.ends[i]; at++ {
				if err := yield(mrt.RIBEntry{Peer: peers[d.slots[at]], Prefix: p, Origin: d.origins[at]}); err != nil {
					return err
				}
			}
		}
		return nil
	}
}

// updateRecord is an update or, when state is set, a state change.
type updateRecord struct {
	u     mrt.Update
	s     mrt.StateChange
	state bool
}

type decodedUpdates struct {
	path  string
	recs  []updateRecord
	stats mrt.Stats
	err   error // what streamUpdates returned, after recs
}

func decodeUpdates(ctx context.Context, path string, peerSet map[mrt.PeerKey]bool) decodedUpdates {
	d := decodedUpdates{path: path}
	d.stats, d.err = streamUpdates(ctx, path, peerSet,
		func(u mrt.Update) error {
			d.recs = append(d.recs, updateRecord{u: u})
			return nil
		},
		func(s mrt.StateChange) error {
			d.recs = append(d.recs, updateRecord{s: s, state: true})
			return nil
		})
	return d
}

const (
	updateWorkers = 2
	updatesAhead  = 16
)

// prefetchReduce returns o set up to reduce [from, end) with dumps decoded on
// workers goroutines and update files on updateWorkers more. The returned
// function stops and waits for them; call it after reduceWindow has returned,
// and use the options for one reduceWindow of that window only.
func prefetchReduce(ctx context.Context, o reduceOpts, from, end time.Time, peers []mrt.PeerKey, workers int) (reduceOpts, func()) {
	peerSet := make(map[mrt.PeerKey]bool, len(peers))
	slot := make(map[mrt.PeerKey]int, len(peers))
	for i, p := range peers {
		peerSet[p], slot[p] = true, i
	}
	ribs, _ := listRIBs(o, from, end)
	upds, _ := listFiles(o.root, o.collector, "updates", "UPDATES", ceilTime(from, 15*time.Minute), end, 15*time.Minute)

	var lastSize atomic.Int64 // entries of the last dump packed, to size the next
	dumps := startOrdered(ctx, len(ribs), workers, workers, func(ctx context.Context, i int) packedDump {
		hint := int(lastSize.Load())
		d := packDump(ctx, ribs[i].path, slot, hint+hint/64)
		lastSize.Store(int64(len(d.slots)))
		return d
	})
	files := startOrdered(ctx, len(upds), updateWorkers, updatesAhead, func(ctx context.Context, i int) decodedUpdates {
		return decodeUpdates(ctx, upds[i].path, peerSet)
	})

	o.dumpTap = func(f fileRef, _ reduce.Dump) reduce.Dump {
		return func(yield func(mrt.RIBEntry) error) error {
			d, err := dumps.take(ctx)
			if err != nil {
				return err
			}
			if d.path != f.path {
				return fmt.Errorf("prefetch: decoded %s, want %s", d.path, f.path)
			}
			return d.dump(peers)(yield)
		}
	}
	o.updates = func(ctx context.Context, f fileRef, _ map[mrt.PeerKey]bool, onUpdate func(mrt.Update) error, onState func(mrt.StateChange) error) (mrt.Stats, error) {
		d, err := files.take(ctx)
		if err != nil {
			return mrt.Stats{}, err
		}
		if d.path != f.path {
			return mrt.Stats{}, fmt.Errorf("prefetch: decoded %s, want %s", d.path, f.path)
		}
		for _, r := range d.recs {
			if r.state {
				err = onState(r.s)
			} else {
				err = onUpdate(r.u)
			}
			if err != nil {
				return d.stats, err
			}
		}
		return d.stats, d.err
	}
	return o, func() {
		dumps.stop()
		files.stop()
	}
}
