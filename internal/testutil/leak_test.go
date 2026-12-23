package testutil

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// fakeTB records what NoLeaks reports and runs its cleanups when told to.
// The embedded TB is the real test's, for the methods not overridden.
type fakeTB struct {
	testing.TB
	cleanups []func()
	errs     []string
}

func (f *fakeTB) Helper()          {}
func (f *fakeTB) Cleanup(c func()) { f.cleanups = append(f.cleanups, c) }
func (f *fakeTB) Errorf(format string, a ...any) {
	f.errs = append(f.errs, fmt.Sprintf(format, a...))
}

// check runs body as a test of its own that starts with NoLeaks, on its own
// goroutine as the testing package does, and returns what NoLeaks reported.
func check(t *testing.T, body func()) string {
	t.Helper()
	f := &fakeTB{TB: t}
	var wg sync.WaitGroup
	wg.Go(func() {
		NoLeaks(f)
		body()
		for _, c := range f.cleanups {
			c()
		}
	})
	wg.Wait()
	return strings.Join(f.errs, "\n")
}

//go:noinline
func parked(ch <-chan struct{}) { <-ch }

//go:noinline
func parkedElsewhere(ch <-chan struct{}) { <-ch }

//go:noinline
func neverWoken() { select {} }

func TestNoLeaksReportsStack(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	defer close(release)
	got := check(t, func() {
		go parked(release)
		go parked(release)
	})
	if !strings.HasPrefix(got, "2 goroutines left") || strings.Count(got, "testutil.parked(") != 2 {
		t.Errorf("reported %q, want two stacks of parked", got)
	}
}

// A goroutine started by a goroutine of the test is the test's too.
func TestNoLeaksReportsDescendants(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	defer close(release)
	got := check(t, func() {
		var wg sync.WaitGroup
		wg.Go(func() { go parked(release) })
		wg.Wait()
	})
	if !strings.HasPrefix(got, "1 goroutines left") || !strings.Contains(got, "testutil.parked(") {
		t.Errorf("reported %q, want the stack of parked", got)
	}
}

// Goroutines that are on their way out when the test ends are waited for.
func TestNoLeaksWaits(t *testing.T) {
	t.Parallel()
	if got := check(t, func() {
		release := make(chan struct{})
		for range 50 {
			go parked(release)
		}
		close(release)
	}); got != "" {
		t.Errorf("reported %q", got)
	}
}

// The number of goroutines is the same before and after, the goroutine is
// another one: a count would miss it.
func TestNoLeaksComparesGoroutinesNotCounts(t *testing.T) {
	t.Parallel()
	old, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	var wg sync.WaitGroup
	wg.Go(func() { parkedElsewhere(old) })
	got := check(t, func() {
		go parked(release)
		close(old)
		wg.Wait()
	})
	if !strings.HasPrefix(got, "1 goroutines left") || !strings.Contains(got, "testutil.parked(") {
		t.Errorf("reported %q, want the stack of parked only", got)
	}
}

// What other tests running at the same time start is not this test's.
func TestNoLeaksIgnoresParallelTests(t *testing.T) {
	t.Parallel()
	release, started := make(chan struct{}), make(chan struct{})
	defer close(release)
	inside := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() { // another test: starts a goroutine while the first runs
		<-inside
		go parkedElsewhere(release)
		close(started)
	})
	if got := check(t, func() {
		close(inside)
		<-started
	}); got != "" {
		t.Errorf("reported another test's goroutine: %q", got)
	}
	wg.Wait()
}

// time.AfterFunc's function runs on a goroutine without labels; the runtime's
// goroutine-leak profile finds it when nothing can wake it. It stays for the
// life of the test process, on purpose. Not parallel: such a goroutine is
// nobody's, so any test running now would report it.
func TestNoLeaksAfterFunc(t *testing.T) {
	got := check(t, func() {
		ran := make(chan struct{})
		time.AfterFunc(0, func() {
			close(ran)
			neverWoken()
		})
		<-ran
	})
	if !strings.HasPrefix(got, "1 goroutines left") || !strings.Contains(got, "testutil.neverWoken(") || !strings.Contains(got, "(leaked)") {
		t.Errorf("reported %q, want the leaked stack of neverWoken", got)
	}
	if again := check(t, func() {}); again != "" {
		t.Errorf("a leak from before NoLeaks was reported: %q", again)
	}
}

// Servers, clients, subtests and synctest bubbles that end cleanly pass.
func TestNoLeaksCleanTest(t *testing.T) {
	NoLeaks(t)
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	resp, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	for i := range 3 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			NoLeaks(t)
			synctest.Test(t, func(*testing.T) { time.Sleep(time.Hour) })
		})
	}
}
