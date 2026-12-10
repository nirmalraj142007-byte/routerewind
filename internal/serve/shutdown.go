package serve

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Step is one stage of a shutdown.
type Step struct {
	Name    string
	Timeout time.Duration // bound of Run's context, > 0
	// Run does the stage. It must return once ctx is done.
	Run func(ctx context.Context) error
}

// Shutdown runs the steps one after another, each under its own timeout. A
// step that fails does not stop the later ones; their errors are joined. The
// server's order is: stop accepting and drain, then cancel the poller, then
// flush logs.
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
