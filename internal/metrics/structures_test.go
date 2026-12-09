package metrics_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/baseline"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/metrics"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// TestMeasureBytes_Structures applies the one helper the same way to the index
// and every baseline built from the real fixture. It checks only that each
// measurement succeeds; it records no figure.
func TestMeasureBytes_Structures(t *testing.T) {
	const base, end = indextest.FixtureUpdatesAt - 60, indextest.FixtureUpdatesAt + 60
	changes, sets := indextest.Fixture(t, base)

	rc, err := mrt.Open(filepath.Join("..", "mrt", "testdata", "rib-head.mrt"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	var entries []mrt.RIBEntry
	var peers []mrt.PeerKey
	seen := map[mrt.PeerKey]bool{}
	if _, err := mrt.ReadRIB(context.Background(), rc, func(e mrt.RIBEntry) error {
		entries = append(entries, e)
		if !seen[e.Peer] && len(peers) < reduce.MaxPeers {
			seen[e.Peer] = true
			peers = append(peers, e.Peer)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	measure := func(name string, build func() any) {
		t.Helper()
		if _, n, err := metrics.MeasureBytes(build); err != nil {
			t.Errorf("%s: %v", name, err)
		} else {
			t.Logf("%s: %d bytes (diagnostic, not evidence)", name, n)
		}
	}
	measure("index", func() any {
		ix, err := index.Build(base, end, changes, sets, nil)
		if err != nil {
			t.Error(err)
		}
		return ix
	})
	measure("B0'", func() any { return baseline.NewMapSlices(base, end, changes, sets) })
	measure("B2b k=64", func() any { return baseline.NewCheckpoint(base, end, changes, sets, 64) })
	measure("B2", func() any {
		pe, err := baseline.NewPerEvent(base, end, changes, sets, -1)
		if err != nil {
			t.Error(err)
		}
		return pe
	})
	measure("B3", func() any {
		in := reduce.NewInterner()
		snap := baseline.SnapshotFromRIB(base, entries, peers, in)
		sets := make([][]uint32, in.Len())
		for i := range sets {
			sets[i] = in.Set(uint32(i)) //nolint:gosec // set ids are uint32
		}
		return baseline.NewSeries([]*baseline.Snapshot{snap}, baseline.TwoHourly, sets)
	})
}
