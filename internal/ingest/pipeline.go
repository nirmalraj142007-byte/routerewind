package ingest

import (
	"compress/bzip2"
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/nirmalraj142007-byte/routerewind/internal/fetch"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
)

// The concurrent ingest pipeline (blueprint §6 Concurrency, R18):
//
//	lister ──idx──▶ open pool (SetLimit(Downloaders)) ──opened──▶ decode pool (Decoders)
//	   ▲                                                               │
//	   └──── window tokens (2 × Decoders) ◀── consume ◀── reorder heap ◀┘
//
// Decoding update files is the CPU cost and runs in parallel, one whole file
// per decoder. The reducer does not: BGP state is ordered per peer, and a
// table dump resyncs every peer at once, so files reach consume strictly in
// file order, on the caller's goroutine.
//
// Table dumps are not opened or decoded by the pipeline. A route-views2 dump
// of 17 peers decodes to about 18M entries (0.5 GB even packed), and there is
// one dump per resync, so nothing would be gained by decoding it ahead. The
// pipeline passes it through as an unopened batch (Deferred) in its place in
// file order, and consume streams it entry by entry into the reducer, as the
// sequential run did (InitFromRIB / Resync take a stream). Every channel holds at most 2 × Decoders items,
// every goroutine belongs to one errgroup, and the first error (or the
// caller's cancellation) cancels everything.

// PipelineConfig sizes the pipeline.
type PipelineConfig struct {
	// Downloaders is how many files are opened (downloaded) at once; 0 is
	// DefaultDownloaders.
	Downloaders int
	// Decoders is how many files are decoded at once; 0 is GOMAXPROCS.
	Decoders int
	// Peers are the peers whose records are kept; the others are dropped at
	// decode time. Record.Peer indexes this slice.
	Peers []mrt.PeerKey
}

// DefaultDownloaders is the download pool's size: polite to RouteViews.
const DefaultDownloaders = 4

func (pc PipelineConfig) withDefaults() PipelineConfig {
	if pc.Downloaders <= 0 {
		pc.Downloaders = DefaultDownloaders
	}
	if pc.Decoders <= 0 {
		pc.Decoders = runtime.GOMAXPROCS(0)
	}
	return pc
}

// RecordKind says what a Record is.
type RecordKind uint8

// Record kinds.
const (
	RecAnnounce RecordKind = iota + 1 // mrt.Update, announcement
	RecWithdraw                       // mrt.Update, withdrawal
	RecState                          // mrt.StateChange
)

const (
	kindMask   = 0x0f
	flagV6     = 0x10
	flagASSet  = 0x20
	flagNoPfx  = 0x40 // the update carried no valid prefix
	maxPeerIdx = 1<<16 - 1
)

// Record is one decoded update-file record of a listed peer, an mrt.Update or
// an mrt.StateChange, packed into 28 bytes (an mrt.Update is 80, with the
// peer's address in each). A busy update file holds millions of records: on
// 2026-11-07 one has 5.6M of the listed peers', 157 MB as Records.
type Record struct {
	Addr   [16]byte // prefix address; IPv4 in the first 4 bytes
	T      uint32
	Origin uint32 // origin ASN; for RecState, Old<<16 | New
	Peer   uint16 // index into PipelineConfig.Peers
	Bits   uint8
	kind   uint8 // RecordKind | flags
}

// Kind returns the record's kind.
func (r *Record) Kind() RecordKind { return RecordKind(r.kind & kindMask) }

// Prefix returns the record's prefix (invalid for a state change).
func (r *Record) Prefix() netip.Prefix {
	if r.kind&flagNoPfx != 0 || r.Kind() == RecState {
		return netip.Prefix{}
	}
	var a netip.Addr
	if r.kind&flagV6 != 0 {
		a = netip.AddrFrom16(r.Addr)
	} else {
		a = netip.AddrFrom4([4]byte(r.Addr[:4]))
	}
	return netip.PrefixFrom(a, int(r.Bits))
}

// Update returns a RecAnnounce or RecWithdraw record as an mrt.Update.
func (r *Record) Update(peers []mrt.PeerKey) mrt.Update {
	return mrt.Update{T: r.T, Peer: peers[r.Peer], Prefix: r.Prefix(), Withdraw: r.Kind() == RecWithdraw,
		Origin: r.Origin, ASSet: r.kind&flagASSet != 0}
}

// State returns a RecState record as an mrt.StateChange.
func (r *Record) State(peers []mrt.PeerKey) mrt.StateChange {
	return mrt.StateChange{T: r.T, Peer: peers[r.Peer], Old: uint16(r.Origin >> 16), New: uint16(r.Origin)} //nolint:gosec // packed
}

func packPrefix(rec *Record, p netip.Prefix) {
	if !p.IsValid() {
		rec.kind |= flagNoPfx
		return
	}
	a := p.Addr()
	if a.Is4() {
		a4 := a.As4()
		copy(rec.Addr[:], a4[:])
	} else {
		rec.Addr = a.As16()
		rec.kind |= flagV6
	}
	rec.Bits = uint8(p.Bits()) //nolint:gosec // 0..128
}

// Batch is one file: a decoded update file, or a table dump left for consume
// to stream (Deferred).
type Batch struct {
	Index   int // position in the files passed to Run
	File    FileRef
	Records []Record // the listed peers' records, in file order
	Stats   mrt.Stats
	Opened  bool // Open succeeded; when false, Err is Open's error
	// Deferred is set for a table dump: the pipeline did not open it, and
	// consume reads it itself (Records, Stats and Err are empty).
	Deferred bool
	buf      *[]Record // the pooled slice Records came from
	// Err is the file's open or decode error. Records decoded before it are
	// kept (a truncated file keeps what it had), except from a corrupt file,
	// which keeps none (decodeUpdates); consume decides whether the error is
	// fatal, as the sequential run did.
	Err error
	// Retried is the first decode's error when the file was damaged and was
	// therefore downloaded and decoded again; Records and Err are the second
	// attempt's.
	Retried error
}

// Stats is what a pipeline run did.
type Stats struct {
	Downloaders, Decoders int
	Files                 int   // files consumed (table dumps included)
	Dumps                 int   // table dumps passed through to consume
	Records               int64 // update-file records consumed
	CompressedBytes       int64 // bytes of update files read (when the source counts them)
	DecodedBytes          int64 // MRT bytes of update files decoded
	Wall                  time.Duration
	// Busy time summed over each stage's goroutines; AdmitWait is the time
	// the lister waited for the window (backpressure).
	OpenBusy, DecodeBusy, ConsumeBusy, AdmitWait time.Duration
	// MaxReorder is the most decoded files the reorder buffer held at once.
	MaxReorder int
}

type openedFile struct {
	i   int
	rc  io.ReadCloser
	err error
}

// Run opens and decodes update files concurrently and calls consume once per
// file, table dumps included (Deferred), in file order, on the caller's
// goroutine. consume must not keep the batch or
// its Records after it returns: the slice is reused. The first error consume
// returns, or ctx's cancellation, stops every stage; Run waits for all of them
// before it returns, so no goroutine outlives it.
func Run(ctx context.Context, src Source, files []FileRef, pc PipelineConfig, consume func(*Batch) error) (Stats, error) {
	pc = pc.withDefaults()
	slots, err := peerSlots(pc.Peers)
	if err != nil {
		return Stats{}, err
	}
	began := time.Now()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	g, gctx := errgroup.WithContext(ctx)

	var pool recordPool
	width := 2 * pc.Decoders
	ro := newReorder(width)
	idx := make(chan int, width)
	opened := make(chan openedFile, width)
	var openBusy, decodeBusy, admitWait atomic.Int64

	// Lister: releases file indexes in order, each once the window has room.
	g.Go(func() error {
		defer close(idx)
		for i := range files {
			t := time.Now()
			if err := ro.admit(gctx); err != nil {
				return err
			}
			admitWait.Add(int64(time.Since(t)))
			select {
			case idx <- i:
			case <-gctx.Done():
				return gctx.Err()
			}
		}
		return nil
	})

	// Open (download) stage: at most Downloaders Opens at once. An Open error
	// is the file's, not the pipeline's: it travels with the batch.
	g.Go(func() error {
		defer close(opened)
		// A plain group: its context would end when Wait returns, while
		// opened bodies (an HTTP stream) are still being decoded under gctx.
		var dl errgroup.Group
		dl.SetLimit(pc.Downloaders)
		for i := range idx {
			if files[i].Kind == KindRIB { // passed through unopened
				select {
				case opened <- openedFile{i: i}:
					continue
				case <-gctx.Done():
					return errors.Join(gctx.Err(), dl.Wait())
				}
			}
			dl.Go(func() error {
				t := time.Now()
				rc, err := src.Open(gctx, files[i])
				openBusy.Add(int64(time.Since(t)))
				select {
				case opened <- openedFile{i: i, rc: rc, err: err}:
					return nil
				case <-gctx.Done():
					if rc != nil {
						_ = rc.Close() // read side, never consumed
					}
					return gctx.Err()
				}
			})
		}
		return dl.Wait()
	})

	// Decode pool: each decoder turns one whole file into a batch.
	for range pc.Decoders {
		g.Go(func() error {
			for {
				var o openedFile
				select {
				case v, ok := <-opened:
					if !ok {
						return nil
					}
					o = v
				case <-gctx.Done():
					return gctx.Err()
				}
				b := &Batch{Index: o.i, File: files[o.i], Err: o.err}
				if files[o.i].Kind == KindRIB {
					b.Deferred = true
				} else if o.err == nil {
					b.Opened = true
					t := time.Now()
					b.buf = pool.get()
					decodeUpdates(gctx, src, o.rc, slots, b)
					decodeBusy.Add(int64(time.Since(t)))
				} else if o.rc != nil {
					_ = o.rc.Close()
				}
				ro.push(b)
			}
		})
	}

	// Consumer: the caller's goroutine, strictly in file order.
	st := Stats{Downloaders: pc.Downloaders, Decoders: pc.Decoders}
	var consumeErr error
	for range files {
		b, err := ro.pop(gctx)
		if err != nil {
			break // cancelled; the cause is reported below
		}
		t := time.Now()
		err = consume(b)
		st.ConsumeBusy += time.Since(t)
		st.add(b)
		pool.put(b)
		if err != nil {
			consumeErr = err
			cancel(err)
			break
		}
		ro.done()
	}
	gerr := g.Wait()
	// Files opened but never decoded (only after a cancellation).
	for o := range opened {
		if o.rc != nil {
			_ = o.rc.Close()
		}
	}
	st.Wall = time.Since(began)
	st.OpenBusy, st.DecodeBusy, st.AdmitWait = time.Duration(openBusy.Load()), time.Duration(decodeBusy.Load()), time.Duration(admitWait.Load())
	st.MaxReorder = ro.MaxOccupancy()
	switch {
	case consumeErr != nil:
		return st, consumeErr
	case ctx.Err() != nil:
		return st, fmt.Errorf("ingest: pipeline: %w", context.Cause(ctx))
	case gerr != nil:
		return st, fmt.Errorf("ingest: pipeline: %w", gerr)
	}
	return st, nil
}

// RunSequential is Run without concurrency: open, decode and consume one
// update file at a time (table dumps pass through Deferred, as in Run). It is the reference the pipeline is tested against.
func RunSequential(ctx context.Context, src Source, files []FileRef, pc PipelineConfig, consume func(*Batch) error) (Stats, error) {
	slots, err := peerSlots(pc.Peers)
	if err != nil {
		return Stats{}, err
	}
	var pool recordPool
	began := time.Now()
	st := Stats{Downloaders: 1, Decoders: 1}
	defer func() { st.Wall = time.Since(began) }()
	for i, f := range files {
		if err := ctx.Err(); err != nil {
			return st, fmt.Errorf("ingest: %w", err)
		}
		b := &Batch{Index: i, File: f, Deferred: f.Kind == KindRIB}
		if !b.Deferred {
			t := time.Now()
			rc, err := src.Open(ctx, f)
			st.OpenBusy += time.Since(t)
			if err != nil {
				b.Err = err
			} else {
				b.Opened = true
				t = time.Now()
				b.buf = pool.get()
				decodeUpdates(ctx, src, rc, slots, b)
				st.DecodeBusy += time.Since(t)
			}
		}
		st.MaxReorder = 1
		t := time.Now()
		err := consume(b)
		st.ConsumeBusy += time.Since(t)
		st.add(b)
		pool.put(b)
		if err != nil {
			return st, err
		}
	}
	return st, nil
}

// recordPool recycles the record slices of consumed batches, so a run does
// not regrow a slice per file. Very large slices (a session reset's file) are
// not kept, so they do not stay pinned after their file.
type recordPool struct{ p sync.Pool }

const maxPooledRecords = 1 << 21 // 56 MB

func (rp *recordPool) get() *[]Record {
	if v, ok := rp.p.Get().(*[]Record); ok {
		return v
	}
	return new([]Record)
}

// put recycles b's records once consume is done with them.
func (rp *recordPool) put(b *Batch) {
	if b.buf == nil || cap(b.Records) > maxPooledRecords {
		return
	}
	buf := b.buf
	*buf = b.Records[:0]
	b.Records, b.buf = nil, nil
	rp.p.Put(buf)
}

func (s *Stats) add(b *Batch) {
	s.Files++
	if b.Deferred {
		s.Dumps++
	}
	s.Records += int64(len(b.Records))
	s.CompressedBytes += b.Stats.CompressedBytes
	s.DecodedBytes += b.Stats.DecodedBytes
}

func peerSlots(peers []mrt.PeerKey) (map[mrt.PeerKey]uint16, error) {
	if len(peers) == 0 {
		return nil, errors.New("ingest: pipeline: no peers")
	}
	if len(peers) > maxPeerIdx {
		return nil, fmt.Errorf("ingest: pipeline: %d peers, at most %d", len(peers), maxPeerIdx)
	}
	slots := make(map[mrt.PeerKey]uint16, len(peers))
	for i, p := range peers {
		if _, dup := slots[p]; !dup {
			slots[p] = uint16(i) //nolint:gosec // checked above
		}
	}
	return slots, nil
}

// corrupt reports whether err says a bzip2 stream failed its own checks (a
// bad block or file checksum, or data that cannot be unpacked).
func corrupt(err error) bool {
	var bad bzip2.StructuralError
	return errors.As(err, &bad)
}

// decodeUpdates decodes the update file of b, opened as rc, into b, and closes
// rc. A damaged file (cut off, or corrupt) is downloaded and decoded once
// more, since a bad download need not be a bad file. A download that did not
// deliver the whole file is not a damaged file: its source has already used
// its attempts, and b.Err is its error, which fails the run.
//
// A file that is still corrupt keeps no records at all: compress/bzip2 hands
// out a block's bytes before it verifies the block's checksum, so records of
// the damaged block can look valid and be wrong, and the reader does not say
// where blocks begin. A file that is only cut off keeps what it had: every
// block it handed out was complete and verified.
func decodeUpdates(ctx context.Context, src Source, rc io.ReadCloser, slots map[mrt.PeerKey]uint16, b *Batch) {
	var broken error
	read := func(rc io.ReadCloser, buf []Record) {
		b.Records, b.Stats, b.Err = decodeFile(ctx, rc, slots, buf)
		broken = downloadErr(rc)
		_ = rc.Close() // read-only
	}
	read(rc, *b.buf)
	if broken == nil && (corrupt(b.Err) || errors.Is(b.Err, mrt.ErrTruncated)) && ctx.Err() == nil {
		first := b.Err
		again, err := src.Open(ctx, b.File)
		switch {
		case err == nil:
			b.Retried = first
			read(again, b.Records)
		case !errors.Is(err, fetch.ErrMissing):
			broken = err
		}
		if broken != nil {
			// Not known to be damaged upstream: fail the run, so that the
			// next one reads the file again, rather than record a gap. The
			// first error is only named: it must not make this one a gap.
			broken = fmt.Errorf("download again (first read: %s): %w", first.Error(), broken)
		}
	}
	if broken != nil {
		b.Records, b.Err = b.Records[:0], broken
		return
	}
	if corrupt(b.Err) {
		b.Records = b.Records[:0]
		b.Stats.Errors = 0 // of records that are all dropped; the file counts
	}
}

// downloadErr is why rc did not deliver the whole file its source announced,
// or nil; a source that cannot tell is taken to have delivered it.
func downloadErr(rc io.ReadCloser) error {
	if d, ok := rc.(interface{ DownloadErr() error }); ok {
		return d.DownloadErr()
	}
	return nil
}

// decodeFile decodes one whole update file into the listed peers' records,
// kept as they are (the reducer decides what to ignore).
func decodeFile(ctx context.Context, r io.Reader, slots map[mrt.PeerKey]uint16, recs []Record) ([]Record, mrt.Stats, error) {
	recs = recs[:0]
	st, err := mrt.ReadUpdates(ctx, r,
		func(u mrt.Update) error {
			slot, ok := slots[u.Peer]
			if !ok {
				return nil
			}
			rec := Record{T: u.T, Origin: u.Origin, Peer: slot, kind: uint8(RecAnnounce)}
			if u.Withdraw {
				rec.kind = uint8(RecWithdraw)
			}
			if u.ASSet {
				rec.kind |= flagASSet
			}
			packPrefix(&rec, u.Prefix)
			recs = append(recs, rec)
			return nil
		},
		func(s mrt.StateChange) error {
			slot, ok := slots[s.Peer]
			if !ok {
				return nil
			}
			recs = append(recs, Record{T: s.T, Origin: uint32(s.Old)<<16 | uint32(s.New), Peer: slot, kind: uint8(RecState)})
			return nil
		})
	return recs, st, err
}
