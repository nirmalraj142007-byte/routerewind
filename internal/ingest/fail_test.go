package ingest

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/manifest"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

// TestCreateOnce: an object already there with the same bytes is success, and
// is logged; with other bytes, of the same size (only the CRC differs) or of
// another, it is an error and the object is left as it was.
func TestCreateOnce(t *testing.T) {
	ctx := t.Context()
	const name = "segments/test/gen-00000002-0123456789ab.rrwd"
	body := []byte("segment bytes")
	for _, tc := range []struct {
		name  string
		again []byte
		ok    bool
	}{
		{"same hash", body, true},
		{"crc mismatch", []byte("segment byteS"), false},
		{"size mismatch", []byte("segment"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newStore(t)
			var logs bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&logs, nil))
			if err := createOnce(ctx, log, st, name, body); err != nil {
				t.Fatal(err)
			}
			if logs.Len() != 0 {
				t.Errorf("first create logged %s", logs.String())
			}
			err := createOnce(ctx, log, st, name, tc.again)
			switch {
			case tc.ok && (err != nil || !strings.Contains(logs.String(), "already exists with the same bytes")):
				t.Errorf("err %v, log %s", err, logs.String())
			case !tc.ok && (err == nil || !strings.Contains(err.Error(), "exists with other bytes")):
				t.Errorf("err %v, want exists with other bytes", err)
			}
			have, _, err := st.Read(ctx, name)
			if err != nil || !bytes.Equal(have, body) {
				t.Errorf("object now %q, %v", have, err)
			}
		})
	}
}

// TestFailHook: without FailAt (RR_FAIL_AT unset), or with a value that is not
// the hook's, a run publishes. With the hook's it panics after writing its
// objects and before the commit, and a rerun without it publishes those same
// objects.
func TestFailHook(t *testing.T) {
	testutil.NoLeaks(t)
	ctx := t.Context()
	rapid.Check(t, func(rt *rapid.T) {
		src := synthSource(rt, 3)
		st := newStore(t)
		cfg := testConfig(synthPeers, 28, time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC))
		if _, err := Full(ctx, cfg, src, st, day(0), day(1)); err != nil {
			rt.Fatal(err)
		}
		cfg.FailAt = rapid.SampledFrom([]string{"", "1", "after_segment"}).Draw(rt, "not the hook")
		if res, err := Incremental(ctx, cfg, src, st, day(2)); err != nil || res.Gen != 2 {
			rt.Fatalf("FailAt %q: %+v, %v", cfg.FailAt, res, err)
		}

		before := manifestObject(ctx, rt, st)
		names := keys(snapshot(rt, st))
		cfg.FailAt = FailAfterSegmentUpload
		func() {
			defer func() {
				if recover() == nil {
					rt.Fatal("the hook did not panic")
				}
			}()
			_, _ = Incremental(ctx, cfg, src, st, day(3))
		}()
		if after := manifestObject(ctx, rt, st); after != before {
			rt.Fatalf("manifest changed: %+v, was %+v", after, before)
		}
		orphans := snapshot(rt, st)
		if len(orphans) != len(names)+2 {
			rt.Fatalf("objects %v, had %v, want a new segment and state", keys(orphans), names)
		}

		cfg.FailAt = ""
		res, err := Incremental(ctx, cfg, src, st, day(3))
		if err != nil || res.Gen != 3 {
			rt.Fatalf("rerun: %+v, %v", res, err)
		}
		for _, n := range []string{res.Segment, res.State} {
			b, _, err := st.Read(ctx, n)
			if err != nil || !bytes.Equal(b, orphans[n]) {
				rt.Fatalf("rerun's %s is not the orphan: %v", n, err)
			}
		}
	})
}

// manifestObject is the manifest's object generation and current generation.
func manifestObject(ctx context.Context, t tb, st store.Store) [2]int64 {
	t.Helper()
	m, objGen, err := manifest.Read(ctx, st, manifest.Name(testEnv))
	if err != nil {
		t.Fatal(err)
	}
	return [2]int64{objGen, int64(m.Current.Gen)} //nolint:gosec // small
}
