package ingest

import (
	"context"
	"errors"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

// CatchUp runs Incremental window after window towards upTo, each run
// advancing at most cfg.MaxSpan and committing its own generation, for as
// long as budget allows: it starts another window only if the time spent so
// far plus the longest window yet still fits in budget. So a job that has
// fallen days behind catches up over as many windows as fit in its timeout,
// and every window it finishes is published even if a later one fails or the
// job is killed (a window is all or nothing: its manifest commit).
//
// It returns the published windows' Results, in order. It stops without error
// when the window reaches upTo, when the budget is spent, or when a run loses
// the manifest race (its Result is last, LostRace set). ErrUpToDate is
// returned (wrapped) only if nothing at all was new. Any other error stops it
// and is returned with the windows published before it. clock nil is
// time.Now.
func CatchUp(ctx context.Context, cfg Config, src Source, st store.Store, upTo time.Time, budget time.Duration, clock func() time.Time) ([]Result, error) {
	if clock == nil {
		clock = time.Now
	}
	began := clock()
	var (
		done    []Result
		longest time.Duration
	)
	for {
		start := clock()
		res, err := Incremental(ctx, cfg, src, st, upTo)
		switch {
		case errors.Is(err, ErrUpToDate) && len(done) > 0:
			return done, nil
		case err != nil:
			return done, err
		}
		done = append(done, res)
		if res.LostRace || !res.UpTo.Before(upTo) {
			return done, nil
		}
		longest = max(longest, clock().Sub(start))
		if spent := clock().Sub(began); spent+longest > budget {
			cfg.log().Info("catch-up budget spent", "windows", len(done), "up_to", res.UpTo,
				"target", upTo, "spent", spent.String(), "longest_window", longest.String(), "budget", budget.String())
			return done, nil
		}
	}
}
