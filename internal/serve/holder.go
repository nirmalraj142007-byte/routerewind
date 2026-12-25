// Package serve holds the read-side serving state, the atomic generation swap
// and the shutdown sequence.
package serve

import (
	"context"
	"sync/atomic"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
)

// Swapper forces a swap: an immediate poll that loads the generation the
// manifest names and publishes it, whether it is newer than the one held or
// the same one again (never an older one). One that is already swapping returns
// ErrBusy. Poller is the Swapper of the server.
type Swapper interface {
	Swap(ctx context.Context) error
}

// Meta describes a generation: what its Index does not itself record.
type Meta struct {
	ChangesIndexed int64
	// UpdatesProcessed is how many updates went into the generation, nil when
	// unknown: only the manifest records it, not the segment.
	UpdatesProcessed *int64
	// CodeVersion is the git SHA of the code that built the generation, as
	// its manifest records it; "" when unknown.
	CodeVersion string
	// PeersTotal is how many peers the dataset was built from: the
	// manifest's peer list when it has one, else IndexPeers of the index.
	// 0 when unknown (a segment without peers_seen and no manifest).
	PeersTotal int
}

// IndexPeers is the most peers any event of ix was seen by, the peer count
// of a dataset loaded without a manifest. Every event is seen by at most the
// peers the index was built from, and in a table dump nearly every prefix is
// seen by all of them. 0 for a segment without peers_seen (version 1 or 2).
func IndexPeers(ix *index.Index) int {
	var most uint8
	for _, n := range ix.PeersSeen {
		most = max(most, n)
	}
	return int(most)
}

// Snapshot is one generation and its description. It is immutable once
// published, so a reader that loads it once sees a consistent pair.
type Snapshot struct {
	Index *index.Index
	Meta  Meta
}

// Holder holds the currently serving generation and the server's state around
// it.
type Holder struct {
	p        atomic.Pointer[Snapshot]
	swaps    atomic.Uint64
	swapping atomic.Bool
	degraded atomic.Bool
	onSwap   atomic.Pointer[func()]
}

// OnSwap sets what Publish calls after the Store of a swap (not of the first
// generation). It runs on the publisher's goroutine, so it must be quick.
func (h *Holder) OnSwap(f func()) { h.onSwap.Store(&f) }

// Snapshot returns the serving generation, or nil before one has been stored.
func (h *Holder) Snapshot() *Snapshot {
	return h.p.Load()
}

// Load returns the active Index, or nil before one has been stored.
func (h *Holder) Load() *index.Index {
	if s := h.p.Load(); s != nil {
		return s.Index
	}
	return nil
}

// Publish atomically makes s the serving generation. s.Index must not be nil.
func (h *Holder) Publish(s Snapshot) {
	if old := h.p.Swap(&s); old != nil {
		h.swaps.Add(1)
		if f := h.onSwap.Load(); f != nil {
			(*f)()
		}
	}
}

// Store publishes ix with what the index itself tells about the generation.
func (h *Holder) Store(ix *index.Index) {
	h.Publish(Snapshot{Index: ix, Meta: Meta{ChangesIndexed: int64(len(ix.Ev)), PeersTotal: IndexPeers(ix)}})
}

// Swaps counts the generations that replaced an earlier one.
func (h *Holder) Swaps() uint64 { return h.swaps.Load() }

// SetSwapping records whether a swap is in progress.
func (h *Holder) SetSwapping(swapping bool) { h.swapping.Store(swapping) }

// Swapping reports whether a swap is in progress.
func (h *Holder) Swapping() bool { return h.swapping.Load() }

// SetDegraded records whether the server is degraded (for example, keeping an
// older generation after a newer one failed validation).
func (h *Holder) SetDegraded(degraded bool) {
	h.degraded.Store(degraded)
}

// Ready implements api.Readiness.
func (h *Holder) Ready() (ready, degraded bool, generation uint64) {
	ix := h.Load()
	if ix == nil {
		return false, h.degraded.Load(), 0
	}
	return true, h.degraded.Load(), ix.Gen
}
