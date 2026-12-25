package metrics

import (
	"sync"
	"testing"
	"time"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// The swap is at second 100. Each request is given by when it ends, relative
// to the Store, and how long it took.
func TestSwapWindows(t *testing.T) {
	const ms = time.Millisecond
	for _, c := range []struct {
		name      string
		end, took time.Duration
		swap      bool
	}{
		{"long before", -30 * time.Second, ms, false},
		{"just over 5 s before", -5*time.Second - ms, ms, false},
		{"exactly 5 s before", -5 * time.Second, ms, true},
		{"just before", -ms, ms, true},
		{"spanning the Store", time.Second, 2 * time.Second, true},
		{"just after", ms, ms, true},
		{"starts exactly 5 s after", 5*time.Second + ms, ms, true},
		{"starts just over 5 s after", 5*time.Second + 2*ms, ms, false},
		{"ends late but started in the window", 9 * time.Second, 6 * time.Second, true},
		{"long after", 40 * time.Second, ms, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			clk := &fakeClock{time.Unix(1000, 0)}
			store := clk.t.Add(100 * time.Second)
			w := NewSwapWindows(clk.now)
			var h SplitHistogram
			if c.end < 0 {
				clk.t = store.Add(c.end)
				w.Observe(&h, c.took)
				clk.t = store
				w.Swapped()
			} else {
				clk.t = store
				w.Swapped()
				clk.t = store.Add(c.end)
				w.Observe(&h, c.took)
			}
			clk.advance(time.Minute)
			if n := w.Undecided(&h); n != 0 {
				t.Fatalf("%d still undecided after a minute", n)
			}
			wantSteady, wantSwap := uint64(1), uint64(0)
			if c.swap {
				wantSteady, wantSwap = 0, 1
			}
			if h.Steady.Count() != wantSteady || h.Swap.Count() != wantSwap {
				t.Errorf("steady %d, swap %d; want %d, %d", h.Steady.Count(), h.Swap.Count(), wantSteady, wantSwap)
			}
		})
	}
}

func TestSwapWindowsUndecided(t *testing.T) {
	clk := &fakeClock{time.Unix(1000, 0)}
	w := NewSwapWindows(clk.now)
	var a, b SplitHistogram
	for range 100 {
		w.Observe(&a, time.Millisecond)
		w.Observe(&b, time.Millisecond)
		clk.advance(time.Second)
	}
	// One request a second: the ones that ended at most 5 s ago wait.
	if n := w.Undecided(&a); n != 5 || a.Steady.Count() != 95 {
		t.Fatalf("undecided %d, steady %d; want 5, 95", n, a.Steady.Count())
	}
	w.Swapped()
	if n := w.Undecided(&b); n != 0 || b.Swap.Count() != 5 || b.Steady.Count() != 95 {
		t.Errorf("after the swap: undecided %d, swap %d, steady %d; want 0, 5, 95", n, b.Swap.Count(), b.Steady.Count())
	}
	if len(w.queue) > 16 {
		t.Errorf("queue of %d entries for 10 in flight", len(w.queue))
	}
}

func TestSwapWindowsConcurrent(t *testing.T) {
	w := NewSwapWindows(time.Now)
	var h SplitHistogram
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for i := range 1000 {
				w.Observe(&h, time.Millisecond)
				if i%100 == 0 {
					w.Swapped()
					w.Undecided(&h)
				}
			}
		})
	}
	wg.Wait()
	w.Swapped()
	if got := h.Steady.Count() + h.Swap.Count(); got != 8000 || w.Undecided(&h) != 0 {
		t.Errorf("filed %d of 8000", got)
	}
}
