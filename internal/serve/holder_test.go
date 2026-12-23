package serve

import (
	"sync"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

func TestHolderReadiness(t *testing.T) {
	testutil.NoLeaks(t)
	var h Holder
	ready, degraded, gen := h.Ready()
	if ready || degraded || gen != 0 || h.Load() != nil {
		t.Fatalf("initial Ready = (%v, %v, %d), Load = %v", ready, degraded, gen, h.Load())
	}

	ix := &index.Index{Gen: 42}
	h.Store(ix)
	ready, degraded, gen = h.Ready()
	if !ready || degraded || gen != 42 || h.Load() != ix {
		t.Fatalf("after Store Ready = (%v, %v, %d), Load = %v", ready, degraded, gen, h.Load())
	}

	h.SetDegraded(true)
	ready, degraded, gen = h.Ready()
	if !ready || !degraded || gen != 42 {
		t.Fatalf("after SetDegraded Ready = (%v, %v, %d)", ready, degraded, gen)
	}
}

func TestHolderConcurrent(t *testing.T) {
	testutil.NoLeaks(t)
	var h Holder
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				h.Store(&index.Index{Gen: uint64(i + 1)}) //nolint:gosec // i >= 0
				h.SetDegraded(i%2 == 0)
				_, _, _ = h.Ready()
				_ = h.Load()
			}
		}()
	}
	wg.Wait()
}

func TestHolderSnapshot(t *testing.T) {
	testutil.NoLeaks(t)
	var h Holder
	if h.Snapshot() != nil || h.Swaps() != 0 || h.Swapping() {
		t.Fatal("empty holder has state")
	}
	n := int64(5)
	h.Publish(Snapshot{Index: &index.Index{Gen: 1}, Meta: Meta{ChangesIndexed: 3, UpdatesProcessed: &n}})
	first := h.Snapshot()
	if h.Swaps() != 0 {
		t.Errorf("first publish counted as a swap")
	}
	h.Store(&index.Index{Gen: 2, Ev: make([]index.Event, 4)})
	if first.Index.Gen != 1 || first.Meta.ChangesIndexed != 3 {
		t.Errorf("a held snapshot changed: %+v", first)
	}
	if s := h.Snapshot(); s.Index.Gen != 2 || s.Meta.ChangesIndexed != 4 || s.Meta.UpdatesProcessed != nil || h.Swaps() != 1 {
		t.Errorf("after swap: %+v, swaps %d", s, h.Swaps())
	}
	h.SetSwapping(true)
	if !h.Swapping() {
		t.Error("Swapping not recorded")
	}
}
