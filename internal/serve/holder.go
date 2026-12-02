// Package serve holds the read-side serving state and atomic generation swap.
package serve

import (
	"sync/atomic"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
)

// Holder holds the currently serving immutable Index generation and whether
// the server is running in degraded mode.
type Holder struct {
	p        atomic.Pointer[index.Index]
	degraded atomic.Bool
}

// Load returns the active Index, or nil before one has been stored.
func (h *Holder) Load() *index.Index {
	return h.p.Load()
}

// Store atomically publishes ix as the active Index.
func (h *Holder) Store(ix *index.Index) {
	h.p.Store(ix)
}

// SetDegraded records whether the server is degraded (for example, keeping an
// older generation after a newer one failed validation).
func (h *Holder) SetDegraded(degraded bool) {
	h.degraded.Store(degraded)
}

// Ready implements api.Readiness.
func (h *Holder) Ready() (ready, degraded bool, generation uint64) {
	ix := h.p.Load()
	if ix == nil {
		return false, h.degraded.Load(), 0
	}
	return true, h.degraded.Load(), ix.Gen
}
