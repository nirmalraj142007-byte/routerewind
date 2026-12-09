package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/netip"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
	"github.com/nirmalraj142007-byte/routerewind/internal/segment"
	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

func TestLoadSegment(t *testing.T) {
	st, err := store.NewDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	ctx := context.Background()

	// Missing segment leaves holder not ready.
	var h serve.Holder
	loadSegment(ctx, st, "segments/local/missing.rrwd", &h, log)
	if ready, _, _ := h.Ready(); ready {
		t.Fatal("expected not ready when segment missing")
	}

	// Corrupt segment leaves holder not ready.
	if _, err := st.Create(ctx, "segments/local/bad.rrwd", bytes.NewReader([]byte("not a segment"))); err != nil {
		t.Fatal(err)
	}
	loadSegment(ctx, st, "segments/local/bad.rrwd", &h, log)
	if ready, _, _ := h.Ready(); ready {
		t.Fatal("expected not ready when segment corrupt")
	}

	// Valid segment loads and makes holder ready.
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
	if _, err := st.Create(ctx, "segments/local/sample.rrwd", &buf); err != nil {
		t.Fatal(err)
	}
	loadSegment(ctx, st, "segments/local/sample.rrwd", &h, log)
	ready, degraded, gen := h.Ready()
	if !ready || degraded || gen != 9 {
		t.Fatalf("Ready = (%v, %v, %d), want (true, false, 9)", ready, degraded, gen)
	}
}
