package serve

import (
	"sync"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
)

func TestHolderReadiness(t *testing.T) {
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
