package serve

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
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
	testutil.NoLeaks(t)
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
	testutil.NoLeaks(t)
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

// slowServer needs `needs` to drain.
type slowServer struct {
	needs  time.Duration
	closed bool
}

func (s *slowServer) Shutdown(ctx context.Context) error {
	select {
	case <-time.After(s.needs):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *slowServer) Close() error {
	s.closed = true
	return nil
}

// The server's own steps: a drain that would take 30 s is cut at 7 s, the
// later steps still run, and all of it fits in what Cloud Run allows, even
// with a loader that never stops.
func TestShutdownFitsCloudRun(t *testing.T) {
	testutil.NoLeaks(t)
	if sum := DrainTimeout + LoaderTimeout + FlushTimeout; DrainTimeout != 7*time.Second || sum >= ShutdownBudget {
		t.Fatalf("drain %v, all steps %v, budget %v", DrainTimeout, sum, ShutdownBudget)
	}
	for _, tc := range []struct {
		name        string
		loaderTakes time.Duration // after being cancelled
		total       time.Duration
		wantErrs    []string
	}{
		{"loader stops", time.Second, 8 * time.Second, []string{"drain http"}},
		{"loader hangs", time.Hour, 9 * time.Second, []string{"drain http", "cancel loader"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := &slowServer{needs: 30 * time.Second}
				ctx, cancel := context.WithCancel(t.Context())
				loaded := make(chan struct{})
				stopped := make(chan struct{})
				var cancelledAt, flushedAt time.Duration
				start := time.Now()
				// Stands for the loader: it takes a while to stop. The test
				// ends it too, so that a hung one does not outlive the bubble.
				go func() {
					defer close(loaded)
					<-ctx.Done()
					cancelledAt = time.Since(start)
					select {
					case <-time.After(tc.loaderTakes):
					case <-stopped:
					}
				}()

				err := Shutdown(t.Context(), DrainStep(srv), LoaderStep(cancel, loaded),
					FlushStep(func() error { flushedAt = time.Since(start); return nil }))
				took := time.Since(start)
				close(stopped)
				<-loaded

				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("Shutdown = %v, want deadline exceeded", err)
				}
				for _, name := range tc.wantErrs {
					if !strings.Contains(err.Error(), name) {
						t.Errorf("error %q does not name %q", err, name)
					}
				}
				if !srv.closed || cancelledAt != 7*time.Second {
					t.Errorf("closed %v, loader cancelled at %v, want the drain cut at 7s", srv.closed, cancelledAt)
				}
				if flushedAt != tc.total || took != tc.total || took >= ShutdownBudget {
					t.Errorf("flushed at %v, took %v, want %v", flushedAt, took, tc.total)
				}
			})
		})
	}
}

// The goroutines of a LoaderStep share its timeout: two that both take 1.5 s
// to stop take 1.5 s together, and one that hangs is given up on at 2 s.
func TestLoaderStepSharesTimeout(t *testing.T) {
	testutil.NoLeaks(t)
	for _, tc := range []struct {
		name          string
		first, second time.Duration
		took          time.Duration
		ok            bool
	}{
		{"both stop", 1500 * time.Millisecond, 1500 * time.Millisecond, 1500 * time.Millisecond, true},
		{"second hangs", time.Second, time.Hour, LoaderTimeout, false},
		{"first hangs", time.Hour, 0, LoaderTimeout, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				release := make(chan struct{})
				var wg sync.WaitGroup
				worker := func(d time.Duration) <-chan struct{} {
					done := make(chan struct{})
					wg.Go(func() {
						defer close(done)
						<-ctx.Done()
						select {
						case <-time.After(d):
						case <-release:
						}
					})
					return done
				}
				start := time.Now()
				err := Shutdown(t.Context(), LoaderStep(cancel, worker(tc.first), worker(tc.second)))
				took := time.Since(start)
				close(release)
				wg.Wait()
				if (err == nil) != tc.ok || took != tc.took {
					t.Errorf("Shutdown = %v after %v, want ok %v after %v", err, took, tc.ok, tc.took)
				}
			})
		})
	}
}
