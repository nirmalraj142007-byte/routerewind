package serve

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/manifest"
	"github.com/nirmalraj142007-byte/routerewind/internal/segment"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

// Errors of the Poller.
var (
	// ErrBusy is returned (wrapped or not) by Trigger and Swap while a poll
	// is running or already requested. The API answers it with 409.
	ErrBusy = errors.New("serve: a swap is already running")
	// ErrNoGeneration is returned (wrapped) by a poll that finds no manifest:
	// nothing has been published yet.
	ErrNoGeneration = errors.New("serve: no generation published")
)

// emptyRetry is how soon a poll is retried while no generation is held, so
// a failed cold load does not wait a whole Interval (Cloud Run's startup
// probe gives an instance 60 s).
const emptyRetry = 5 * time.Second

// Poller keeps Holder on the newest valid generation the manifest names
// (blueprint §5 "Publish and swap", §6 Concurrency, DDR-3). It is the only
// writer of Holder: on every tick, and when asked by Trigger or Swap, it reads
// the manifest and, if it names a newer generation than the one held, loads
// that segment (segment.Load streams each section into its array, checks its
// CRC and runs index.Validate) and only then publishes it with one atomic
// Store. A load that fails leaves the held generation serving, marks the
// server degraded and is retried on the next tick. While none is held (a cold
// start), the newest previous generation the manifest names that loads is
// served instead, degraded, until a newer one loads (blueprint §5, "Segment").
//
// Swap alone also reloads the generation already held: the whole load and
// the Store, so that a swap can be forced and measured when nothing newer is
// published.
//
// Readers Load the pointer once per request and keep it, so a request
// answers wholly from the generation it started on.
type Poller struct {
	St       store.Store
	Manifest string // object name, manifest.Name(env)
	Holder   *Holder
	Interval time.Duration // between polls, > 0
	Log      *slog.Logger  // nil: slog.Default()
	// Started is when the process started; the coldload log reports the
	// time since. Zero: when Run was called.
	Started time.Time

	once sync.Once
	// requested polls. A nil reply channel is Trigger's; one with a channel
	// is Swap's, and reloads the generation even when it is the one held.
	reqs chan chan<- error
	busy atomic.Bool // a poll is running
}

func (p *Poller) init() {
	p.once.Do(func() { p.reqs = make(chan chan<- error, 1) })
}

func (p *Poller) log() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.Default()
}

// Run polls at once, then every Interval and whenever Trigger or Swap asks,
// until ctx is cancelled; then it returns nil. Polls run one at a time, on
// Run's goroutine, under ctx: cancelling it abandons a load in progress, and
// the held generation stays. It returns an error only for a Poller that
// cannot run.
func (p *Poller) Run(ctx context.Context) error {
	switch {
	case p.St == nil || p.Holder == nil:
		return errors.New("serve: poller needs a store and a holder")
	case p.Manifest == "":
		return errors.New("serve: poller needs a manifest name")
	case p.Interval <= 0:
		return fmt.Errorf("serve: poll interval %v", p.Interval)
	}
	p.init()
	started := p.Started
	if started.IsZero() {
		started = time.Now()
	}

	timer := time.NewTimer(0) // the cold load, now
	defer timer.Stop()
	for {
		var reply chan<- error
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		case reply = <-p.reqs:
		}
		err := p.poll(ctx, started, reply != nil)
		if reply != nil {
			reply <- err // buffered: never blocks
		}
		if ctx.Err() != nil {
			return nil
		}
		next := p.Interval
		if p.Holder.Snapshot() == nil {
			next = min(next, emptyRetry)
		}
		timer.Reset(next)
	}
}

// Trigger asks Run for a poll now, which loads only a newer generation, and
// returns at once. It returns ErrBusy while a poll is running or one is already
// requested.
func (p *Poller) Trigger() error { return p.request(nil) }

// Swap implements Swapper: it asks Run for a poll that loads the manifest's
// generation even if it is the one held, and waits for its outcome: nil when
// that generation has been loaded and published; an error when it was refused,
// even if a previous one is served instead. If the manifest names an older
// one than is held, nothing is loaded and it returns nil. If ctx ends first,
// Swap returns its error and the poll goes on.
func (p *Poller) Swap(ctx context.Context) error {
	reply := make(chan error, 1)
	if err := p.request(reply); err != nil {
		return err
	}
	select {
	case err := <-reply:
		return err
	case <-ctx.Done():
		return fmt.Errorf("serve: swap: %w", ctx.Err())
	}
}

func (p *Poller) request(reply chan<- error) error {
	p.init()
	if p.busy.Load() {
		return ErrBusy
	}
	select {
	case p.reqs <- reply:
		return nil
	default:
		return ErrBusy
	}
}

// Busy reports whether a poll is running.
func (p *Poller) Busy() bool { return p.busy.Load() }

// poll reads the manifest and loads and publishes the generation it names if
// that is newer than the one held, or, when reload is set, is the one held.
// With none held it falls back to the previous generations.
func (p *Poller) poll(ctx context.Context, started time.Time, reload bool) error {
	p.busy.Store(true)
	defer p.busy.Store(false)

	m, _, err := manifest.Read(ctx, p.St, p.Manifest)
	if err != nil {
		p.log().Warn("poll", "event", "poll_failed", "manifest", p.Manifest, "err", err)
		return fmt.Errorf("serve: poll: %w", err)
	}
	if m.Current.Gen == 0 {
		p.log().Warn("poll", "event", "poll_failed", "manifest", p.Manifest, "err", ErrNoGeneration)
		return fmt.Errorf("serve: poll %s: %w", p.Manifest, ErrNoGeneration)
	}
	held := p.Holder.Snapshot()
	same := held != nil && m.Current.Gen == held.Index.Gen
	if held != nil && (m.Current.Gen < held.Index.Gen || same && !reload) {
		return nil
	}

	// /v1/meta reports swapping exactly while a generation loads.
	p.Holder.SetSwapping(true)
	defer p.Holder.SetSwapping(false)
	ref := m.Current
	began := time.Now()
	ix, stats, err := p.load(ctx, ref)
	codeVersion := m.CodeVersion
	// refused is why the current generation is not the one published below;
	// nil when it is.
	var refused error
	if err != nil {
		if ctx.Err() != nil { // shutting down: the generation is not at fault
			return fmt.Errorf("serve: load generation %d: %w", ref.Gen, err)
		}
		// A failed reload of the held generation leaves the newest one
		// serving, so the server is no worse off: not degraded.
		if !same {
			p.Holder.SetDegraded(true)
		}
		heldGen := uint64(0)
		if held != nil {
			heldGen = held.Index.Gen
		}
		p.rejected(ref, heldGen, !same, err)
		refused = fmt.Errorf("serve: load generation %d: %w", ref.Gen, err)
		if held != nil {
			return refused
		}
		var ok bool
		began = time.Now()
		if ref, ix, stats, ok = p.loadPrevious(ctx, m.Previous); !ok {
			if ctx.Err() == nil {
				p.log().Error("no generation the manifest names loads: not ready", "event", "no_generation_loads",
					"current", m.Current.Gen, "previous_tried", len(m.Previous), "err", err)
			}
			return refused
		}
		p.log().Warn("serving a previous generation", "event", "fallback",
			"serving_gen", ref.Gen, "refused_gen", m.Current.Gen, "degraded", true)
		// The manifest records the code version of the current generation
		// only.
		codeVersion = ""
	}
	loadDur := time.Since(began)

	updates := ref.UpdatesProcessed
	peers := len(m.Peers)
	if peers == 0 {
		peers = IndexPeers(ix)
	}
	// The one write readers can observe. Everything the loader wrote into ix
	// happens before this Store, so a reader whose Load returns it sees all
	// of it (Go memory model, sync/atomic).
	p.Holder.Publish(Snapshot{Index: ix, Meta: Meta{
		ChangesIndexed: ref.ChangesIndexed, UpdatesProcessed: &updates, CodeVersion: codeVersion, PeersTotal: peers,
	}})
	p.Holder.SetDegraded(refused != nil)

	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
	attrs := []any{
		"gen", ix.Gen,
		"segment", ref.Segment,
		"read_ms", ms(stats.Read),
		"crc_ms", ms(stats.CRC),
		"lpm_ms", ms(stats.LPM),
		"forest_ms", ms(stats.Forest),
		"validate_ms", ms(stats.Validate),
		"load_ms", ms(loadDur),
		"bytes", stats.Bytes,
		"prefixes", len(ix.Prefixes),
		"events", len(ix.Ev),
		"code_version", codeVersion,
	}
	if held == nil {
		p.log().Info("generation loaded", append([]any{"event", "coldload"},
			append(attrs, "since_start_ms", ms(time.Since(started)))...)...)
	} else {
		p.log().Info("generation swapped", append([]any{"event", "swap"},
			append(attrs, "from_gen", held.Index.Gen, "reload", same, "swaps", p.Holder.Swaps())...)...)
	}
	return refused
}

// rejected logs that ref's segment did not load, and why.
func (p *Poller) rejected(ref manifest.GenRef, servingGen uint64, degraded bool, err error) {
	p.log().Error("generation rejected", "event", "swap_failed", "gen", ref.Gen,
		"serving_gen", servingGen, "segment", ref.Segment, "degraded", degraded, "err", err)
}

// loadPrevious loads the first of refs, newest first, that passes its checks.
// The memory of each failed load is freed before the next one starts: two
// segments' arrays do not fit the server's memory limit beside each other.
func (p *Poller) loadPrevious(ctx context.Context, refs []manifest.GenRef) (manifest.GenRef, *index.Index, segment.LoadStats, bool) {
	for _, ref := range refs {
		debug.FreeOSMemory()
		if ctx.Err() != nil {
			break
		}
		ix, stats, err := p.load(ctx, ref)
		if err == nil {
			return ref, ix, stats, true
		}
		if ctx.Err() == nil {
			p.rejected(ref, 0, true, err)
		}
	}
	return manifest.GenRef{}, nil, segment.LoadStats{}, false
}

// load opens ref's segment and loads it. It never returns an index that
// failed its checks, nor one of another generation than ref's.
func (p *Poller) load(ctx context.Context, ref manifest.GenRef) (*index.Index, segment.LoadStats, error) {
	rc, attrs, err := p.St.ReaderAt(ctx, ref.Segment)
	if err != nil {
		return nil, segment.LoadStats{}, fmt.Errorf("open %s: %w", ref.Segment, err)
	}
	defer func() { _ = rc.Close() }()
	ix, stats, err := segment.Load(ctx, rc, attrs.Size)
	if err != nil {
		return nil, stats, fmt.Errorf("%s: %w", ref.Segment, err)
	}
	if ix.Gen != ref.Gen {
		return nil, stats, fmt.Errorf("%s holds generation %d, the manifest names %d", ref.Segment, ix.Gen, ref.Gen)
	}
	return ix, stats, nil
}
