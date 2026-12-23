package ingest

import (
	"bytes"
	"context"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
	"github.com/nirmalraj142007-byte/routerewind/internal/segment"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

// windowOf checks the published generation against the window invariant and
// returns its pending Changes: the segment's window ends at to exactly, no
// event is stamped at or after it, and every pending Change is.
func windowOf(t tb, p published, to time.Time) []reduce.Change {
	t.Helper()
	ix := p.ix
	if ix.End != to.Unix() {
		t.Fatalf("generation %d: window end %d, want to = %d", p.m.Current.Gen, ix.End, to.Unix())
	}
	for _, e := range ix.Ev {
		if ix.Base+int64(e.T) >= ix.End {
			t.Fatalf("generation %d: event at %d, at or after the end %d", p.m.Current.Gen, ix.Base+int64(e.T), ix.End)
		}
	}
	st, err := segment.LoadState(context.Background(), bytes.NewReader(p.state), int64(len(p.state)))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range st.Pending {
		if int64(c.T) < ix.End {
			t.Fatalf("generation %d: pending change at %d, before the end %d", p.m.Current.Gen, c.T, ix.End)
		}
	}
	return st.Pending
}

// hasEvent reports whether ix has an event of c's prefix at c's time with
// c's set.
func hasEvent(ix *index.Index, c reduce.Change) bool {
	id, ok := ix.LPM.Get(c.Prefix)
	if !ok {
		return false
	}
	for _, e := range ix.Ev[ix.Off[id]:ix.Off[id+1]] {
		if ix.Base+int64(e.T) == int64(c.T) {
			return e.Set == c.Set
		}
	}
	return false
}

// TestLateRecordsWaitForNextGeneration: records stamped at or after a run's
// to (the last update file of a day runs a few seconds past midnight) never
// become events of that run's segment. They change only the reducer state, are
// carried in it as pending Changes, and are events of the next generation.
func TestLateRecordsWaitForNextGeneration(t *testing.T) {
	testutil.NoLeaks(t)
	ctx := t.Context()
	carried := 0
	rapid.Check(t, func(rt *rapid.T) {
		days := rapid.IntRange(2, 3).Draw(rt, "days")
		cfg := testConfig(synthPeers, 28, time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC))
		src := synthSource(rt, days)
		st := newStore(t)
		if _, err := Full(ctx, cfg, src, st, day(0), day(1)); err != nil {
			rt.Fatal(err)
		}
		pending := windowOf(rt, current(rt, st), day(1))
		for d := 2; d <= days; d++ {
			if _, err := Incremental(ctx, cfg, src, st, day(d)); err != nil {
				rt.Fatal(err)
			}
			p := current(rt, st)
			for _, c := range pending {
				if int64(c.T) < p.ix.End {
					carried++
					if !hasEvent(p.ix, c) {
						rt.Fatalf("generation %d: pending change %+v of the previous generation is not an event", p.m.Current.Gen, c)
					}
				}
			}
			pending = windowOf(rt, p, day(d))
		}
	})
	// The generator spills records past a day's end often enough that some
	// of the cases exercise the carry.
	if carried == 0 {
		t.Fatal("no case carried a pending change into the next generation")
	}
	t.Logf("%d pending changes carried into a next generation", carried)
}
