package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"testing"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/config"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/manifest"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
	"github.com/nirmalraj142007-byte/routerewind/internal/segment"
	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

// The server's poller reads the manifest of RR_PREFIX and serves what it
// names; before anything is published it is not ready.
func TestNewPoller(t *testing.T) {
	st, err := store.NewDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(func(k string) string {
		return map[string]string{"RR_PREFIX": "local", "RR_POLL_INTERVAL": "1h"}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	var h serve.Holder
	p := newPoller(cfg, st, &h, slog.New(slog.DiscardHandler), time.Now())
	if p.Manifest != "local/manifest.json" || p.Interval != time.Hour {
		t.Fatalf("poller %q every %v", p.Manifest, p.Interval)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	swap := func() error {
		for {
			err := p.Swap(ctx)
			if !errors.Is(err, serve.ErrBusy) {
				return err
			}
			time.Sleep(time.Millisecond) // the cold-load poll is running
		}
	}
	if err := swap(); !errors.Is(err, serve.ErrNoGeneration) {
		t.Fatalf("empty store: %v", err)
	}
	if ready, _, _ := h.Ready(); ready {
		t.Fatal("ready with nothing published")
	}

	ix, err := index.Build(1000, 2000, []reduce.Change{
		{T: 1010, Prefix: netip.MustParsePrefix("8.8.8.0/24"), Set: 1},
	}, indextest.Sets(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, _, err := segment.Write(&buf, ix, segment.Meta{Gen: 9}); err != nil {
		t.Fatal(err)
	}
	seg := "segments/local/gen-00000009.rrwd"
	if _, err := st.Create(ctx, seg, &buf); err != nil {
		t.Fatal(err)
	}
	m := manifest.Manifest{Schema: manifest.Schema, WindowDays: 28,
		Current: manifest.GenRef{Gen: 9, Segment: seg, State: "state/local/s9.bin"}}
	if err := manifest.Commit(ctx, st, manifest.Name("local"), m, 0); err != nil {
		t.Fatal(err)
	}
	if err := swap(); err != nil {
		t.Fatal(err)
	}
	if ready, degraded, gen := h.Ready(); !ready || degraded || gen != 9 {
		t.Fatalf("Ready = (%v, %v, %d), want (true, false, 9)", ready, degraded, gen)
	}
}
