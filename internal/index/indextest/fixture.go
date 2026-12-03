package indextest

import (
	"context"
	"net/netip"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// FixtureUpdatesAt is the second every record of updates-head.mrt is stamped
// with: 2018-04-24 11:00:00 UTC.
const FixtureUpdatesAt = 1524567600

// Fixture reduces the committed RouteViews fixtures in internal/mrt/testdata,
// with the table dump taken at base. (It really is from 12:00, an hour after
// the updates.) It returns the changes and the origin sets by set ID. The
// path is relative, so it serves tests of packages directly under internal.
func Fixture(t testing.TB, base uint32) ([]reduce.Change, [][]uint32) {
	t.Helper()
	ctx := context.Background()
	read := func(name string, f func(path string) error) {
		t.Helper()
		if err := f(filepath.Join("..", "mrt", "testdata", name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	var updates []mrt.Update
	read("updates-head.mrt", func(path string) error {
		rc, err := mrt.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		_, err = mrt.ReadUpdates(ctx, rc, func(u mrt.Update) error { updates = append(updates, u); return nil }, nil)
		return err
	})
	var entries []mrt.RIBEntry
	read("rib-head.mrt", func(path string) error {
		rc, err := mrt.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		_, err = mrt.ReadRIB(ctx, rc, func(e mrt.RIBEntry) error { entries = append(entries, e); return nil })
		return err
	})

	// The peers in order of appearance, those with updates first.
	var peers []mrt.PeerKey
	add := func(p mrt.PeerKey) {
		if len(peers) < reduce.MaxPeers && !slices.Contains(peers, p) {
			peers = append(peers, p)
		}
	}
	for _, u := range updates {
		add(u.Peer)
	}
	for _, e := range entries {
		add(e.Peer)
	}

	in := reduce.NewInterner()
	var changes []reduce.Change
	red, err := reduce.New(peers, in, func(c reduce.Change) { changes = append(changes, c) })
	if err != nil {
		t.Fatal(err)
	}
	err = red.InitFromRIB(base, func(yield func(mrt.RIBEntry) error) error {
		for _, e := range entries {
			if err := yield(e); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range updates {
		red.ApplyUpdate(u)
	}
	red.Flush()
	sets := make([][]uint32, in.Len())
	for i := range sets {
		sets[i] = in.Set(uint32(i)) //nolint:gosec // small
	}
	return changes, sets
}

// MixFixtureQueries changes queries generated inside announced prefixes (by
// querygen.Differential) so that some fall on the second before and some on
// addresses that need not be announced at all.
func MixFixtureQueries(qs []oracle.Query, base int64) {
	for i := range qs {
		switch i % 100 {
		case 10: // a boundary
			qs[i].T = max(qs[i].T-1, base)
		case 11:
			qs[i].IP = netip.AddrFrom4([4]byte{byte(i >> 8), byte(i), 1, 1}) //nolint:gosec // any address will do
		}
	}
}
