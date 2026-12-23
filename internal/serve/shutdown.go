package serve

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Cloud Run kills the container about ShutdownBudget after SIGTERM. The three
// steps' bounds add up to less, so a slow drain cannot starve the later ones.
const (
	ShutdownBudget = 10 * time.Second
	DrainTimeout   = 7 * time.Second
	LoaderTimeout  = 2 * time.Second
	FlushTimeout   = 500 * time.Millisecond
)

// Server is the part of *http.Server that draining needs.
type Server interface {
	Shutdown(ctx context.Context) error
	Close() error
}

// DrainStep stops srv accepting and gives in-flight requests DrainTimeout to
// finish; then it closes the connections of those still running.
func DrainStep(srv Server) Step {
	return Step{Name: "drain http", Timeout: DrainTimeout, Run: func(ctx context.Context) error {
		if err := srv.Shutdown(ctx); err != nil {
			_ = srv.Close() // the drain error is the one to report
			return err
		}
		return nil
	}}
}

// LoaderStep cancels the background goroutines that read the store (the one
// that loads generations, the conflicts reads) and waits until every channel
// of done is closed. They are cancelled together and share LoaderTimeout.
func LoaderStep(cancel func(), done ...<-chan struct{}) Step {
	return Step{Name: "cancel loader", Timeout: LoaderTimeout, Run: func(ctx context.Context) error {
		cancel()
		for _, d := range done {
			select {
			case <-d:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}}
}

// FlushStep flushes the logs with sync. Its error is ignored: slog writes
// straight to stdout, and syncing a pipe or terminal fails harmlessly.
func FlushStep(sync func() error) Step {
	return Step{Name: "flush logs", Timeout: FlushTimeout, Run: func(context.Context) error {
		_ = sync()
		return nil
	}}
}

// Step is one stage of a shutdown.
type Step struct {
	Name    string
	Timeout time.Duration // bound of Run's context, > 0
	// Run does the stage. It must return once ctx is done.
	Run func(ctx context.Context) error
}

// Shutdown runs the steps one after another, each under its own timeout. A
// step that fails does not stop the later ones; their errors are joined. The
// server's order is: stop accepting and drain, then cancel the poller and the
// conflicts reads, then flush logs.
//
// Steps run on the calling goroutine, so none outlives Shutdown. ctx bounds
// the whole sequence: pass one that is not already cancelled.
func Shutdown(ctx context.Context, steps ...Step) error {
	var errs []error
	for _, s := range steps {
		if err := runStep(ctx, s); err != nil {
			errs = append(errs, fmt.Errorf("serve: shutdown: %s: %w", s.Name, err))
		}
	}
	return errors.Join(errs...)
}

func runStep(ctx context.Context, s Step) error {
	ctx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	return s.Run(ctx)
}
