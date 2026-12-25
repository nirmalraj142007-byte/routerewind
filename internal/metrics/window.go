package metrics

import (
	"sync"
	"time"
)

// SwapGuard is how far each side of a swap's atomic Store the swap window
// reaches: a request is in it when any part of the request lies within
// SwapGuard of a Store (blueprint §10, R32).
const SwapGuard = 5 * time.Second

// SplitHistogram is one latency series divided by swap window. A request that
// finished less than SwapGuard ago is in neither half yet: a swap may still
// come close enough to claim it. Only SwapWindows writes one.
type SplitHistogram struct {
	Steady, Swap Histogram

	undecided uint64 // guarded by the mutex of the SwapWindows
}

// SwapWindows files each observed duration under the swap window or the steady
// state. It is safe for concurrent use.
type SwapWindows struct {
	now func() time.Time

	mu       sync.Mutex
	lastSwap time.Time // zero before the first swap
	// queue[head:] are the undecided requests, oldest end first.
	queue []undecidedObs
	head  int
}

type undecidedObs struct {
	end  time.Time
	took time.Duration
	h    *SplitHistogram
}

// NewSwapWindows returns a SwapWindows that reads the time from now, which
// must not be nil.
func NewSwapWindows(now func() time.Time) *SwapWindows { return &SwapWindows{now: now} }

// Swapped records that a swap's Store happened now. Call it right after the
// Store.
func (w *SwapWindows) Swapped() {
	w.mu.Lock()
	defer w.mu.Unlock()
	at := w.now()
	w.settle(at)
	// What is left ended at most SwapGuard before this Store.
	for _, o := range w.queue[w.head:] {
		o.h.Swap.Observe(o.took)
		o.h.undecided--
	}
	w.queue, w.head, w.lastSwap = w.queue[:0], 0, at
}

// Observe files a request that has just ended and lasted took.
func (w *SwapWindows) Observe(h *SplitHistogram, took time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	end := w.now() // read under the lock, so the queue stays in order
	w.settle(end)
	if !w.lastSwap.IsZero() && !end.Add(-took).After(w.lastSwap.Add(SwapGuard)) {
		h.Swap.Observe(took) // it started inside the window after the Store
		return
	}
	w.queue = append(w.queue, undecidedObs{end: end, took: took, h: h})
	h.undecided++
}

// Undecided settles what can be settled and returns how many requests of h are
// still too recent to file. Read h.Steady and h.Swap after it.
func (w *SwapWindows) Undecided(h *SplitHistogram) uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.settle(w.now())
	return h.undecided
}

// settle files as steady every queued request that ended more than SwapGuard
// before now: no later Store can come within SwapGuard of it. w.mu is held.
func (w *SwapWindows) settle(now time.Time) {
	for w.head < len(w.queue) && now.Sub(w.queue[w.head].end) > SwapGuard {
		o := w.queue[w.head]
		o.h.Steady.Observe(o.took)
		o.h.undecided--
		w.head++
	}
	// Reuse the space in front once it is the larger part.
	if w.head > len(w.queue)/2 {
		w.queue = w.queue[:copy(w.queue, w.queue[w.head:])]
		w.head = 0
	}
}
