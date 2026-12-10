package serve

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// sleepStep works for d on a goroutine of its own, as srv.Shutdown or a
// poller does, and stops early if ctx is done.
func sleepStep(order *[]string, name string, d, timeout time.Duration) Step {
	return Step{Name: name, Timeout: timeout, Run: func(ctx context.Context) error {
		*order = append(*order, name)
		done := make(chan struct{})
		go func() {
			defer close(done)
			select {
			case <-time.After(d):
			case <-ctx.Done():
			}
		}()
		<-done
		return ctx.Err()
	}}
}

// synctest.Test fails if a goroutine of the bubble is still blocked when the
// function returns, so passing also shows that none is left behind.
func TestShutdownSynctest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var order []string
		start := time.Now()
		err := Shutdown(t.Context(),
			sleepStep(&order, "drain", 7*time.Second, 10*time.Second),
			sleepStep(&order, "poller", 2*time.Second, 5*time.Second),
			sleepStep(&order, "logs", time.Second, 2*time.Second),
		)
		if err != nil {
			t.Fatalf("Shutdown = %v", err)
		}
		if got := time.Since(start); got != 10*time.Second {
			t.Errorf("took %v of fake time, want 10s", got)
		}
		if want := []string{"drain", "poller", "logs"}; !slices.Equal(order, want) {
			t.Errorf("order = %v, want %v", order, want)
		}
	})
}

func TestShutdownBoundsEachStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var order []string
		start := time.Now()
		err := Shutdown(t.Context(),
			sleepStep(&order, "drain", time.Hour, 10*time.Second),
			sleepStep(&order, "poller", time.Hour, 5*time.Second),
			sleepStep(&order, "logs", time.Second, 2*time.Second),
		)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Shutdown = %v, want deadline exceeded", err)
		}
		if got := time.Since(start); got != 16*time.Second {
			t.Errorf("took %v of fake time, want 10s + 5s + 1s", got)
		}
		if len(order) != 3 {
			t.Errorf("ran %v, want all three steps after the failures", order)
		}
	})
}
