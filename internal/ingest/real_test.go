package ingest

import (
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

// Real data: the first two days of the pinned window (data/lock.json).
const realRoot = "../../data/raw"

var realDay1 = time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC)

func realPeers(t testing.TB) []mrt.PeerKey {
	t.Helper()
	b, err := os.ReadFile("../../data/peers.json")
	if err != nil {
		t.Fatal(err)
	}
	var pj []struct {
		Addr string `json:"addr"`
		ASN  uint32 `json:"asn"`
	}
	if err := json.Unmarshal(b, &pj); err != nil {
		t.Fatal(err)
	}
	var out []mrt.PeerKey
	for _, p := range pj {
		out = append(out, mrt.PeerKey{Addr: netip.MustParseAddr(p.Addr), ASN: p.ASN})
	}
	return out
}

// TestIncrementalEqualsFull_Real is TestProp_IncrementalEqualsFull on RouteViews
// data: Full over day 1 then Incremental to the end of day 2, against Full over
// days 1-2, with a 1-day window so the retention cut drops day 1. Skipped
// unless data/raw holds both days and RR_REAL_DATA=1: it decodes four days of
// updates (well over go test's default 10-minute timeout under -race), so it
// is run on purpose, with -timeout 0.
func TestIncrementalEqualsFull_Real(t *testing.T) {
	testutil.NoLeaks(t)
	if os.Getenv("RR_REAL_DATA") != "1" {
		t.Skip("set RR_REAL_DATA=1 (and -timeout 0) to run on data/raw")
	}
	src := DirSource{Root: realRoot, Collector: "route-views2"}
	day2End := realDay1.Add(48 * time.Hour)
	files, err := src.Files(t.Context(), realDay1.Add(-time.Nanosecond), day2End)
	if err != nil {
		t.Fatal(err)
	}
	var rib, upd int
	for _, f := range files {
		if f.Kind == KindRIB {
			rib++
		} else {
			upd++
		}
	}
	if rib < 24 || upd < 192 {
		t.Skipf("data/raw has %d dumps and %d update files of the pinned days 1-2 (%s), want 24 and 192",
			rib, upd, filepath.Join(realRoot, "route-views2"))
	}
	peers := realPeers(t)
	cfg := testConfig(peers, 1, time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC))
	cfg.Log = nil       // progress to the test log via the default logger
	cfg.UpdateEvery = 0 // RouteViews: a file every 15 minutes

	ctx := t.Context()
	inc := newStore(t)
	r1, err := Full(ctx, cfg, src, inc, realDay1, realDay1.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	r2, err := Incremental(ctx, cfg, src, inc, day2End)
	if err != nil {
		t.Fatal(err)
	}
	full := newStore(t)
	rf, err := Full(ctx, cfg, src, full, realDay1, day2End)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("local · %d peers · full day 1: %+v", len(peers), r1)
	t.Logf("incremental day 2: %+v", r2)
	t.Logf("full days 1-2: %+v", rf)
	pi, pf := current(t, inc), current(t, full)
	is, ist, fs, fst := sameAsFull(t, pi, pf)
	t.Logf("index sha256       incremental %x  full %x", pi.ix.SHA256(), pf.ix.SHA256())
	t.Logf("segment sha256     incremental %s  full %s", is, fs)
	t.Logf("state sha256       incremental %s  full %s", ist, fst)
	t.Logf("P %d  E %d  window [%s, %s)", len(pi.ix.Prefixes), len(pi.ix.Ev),
		time.Unix(pi.ix.Base, 0).UTC().Format(time.RFC3339), time.Unix(pi.ix.End, 0).UTC().Format(time.RFC3339))
}
