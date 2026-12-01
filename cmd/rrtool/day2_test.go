package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fixtures = "../../internal/mrt/testdata"

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src) //nolint:gosec // test fixture path
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0o600); err != nil { //nolint:gosec // path under t.TempDir()
		t.Fatal(err)
	}
}

// TestDay2OnFixtures runs the whole report on a tiny fake layout: the
// update and RIB fixtures stand in for the day's first files and for the
// incident window (plain, uncompressed files are accepted).
func TestDay2OnFixtures(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "raw")
	rv := filepath.Join(root, "route-views2")
	upd := filepath.Join(fixtures, "updates-head.mrt")
	rib := filepath.Join(fixtures, "rib-head.mrt")
	copyFile(t, upd, filepath.Join(rv, "2026.11", "UPDATES", "updates.20261128.0000"))
	copyFile(t, upd, filepath.Join(rv, "2026.11", "UPDATES", "updates.20261128.0015"))
	copyFile(t, filepath.Join(fixtures, "updates-head.mrt.bz2"), filepath.Join(rv, "2026.11", "UPDATES", "updates.20261128.0030.bz2"))
	copyFile(t, rib, filepath.Join(rv, "2026.11", "RIBS", "rib.20261128.0000"))
	copyFile(t, upd, filepath.Join(rv, "2018.04", "UPDATES", "updates.20180424.1100"))
	copyFile(t, rib, filepath.Join(rv, "2018.04", "RIBS", "rib.20180424.1200"))

	out := filepath.Join(dir, "results")
	peers := filepath.Join(dir, "peers.json")
	var stdout bytes.Buffer
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	err := run(context.Background(), []string{"day2",
		"-root", root, "-collector", "route-views2", "-day", "2026-11-28",
		"-incident-from", "2018-04-24T08:00:00Z", "-incident-to", "2018-04-24T16:00:00Z",
		"-out", out, "-peers", peers}, &stdout, log)
	if err != nil {
		t.Fatal(err)
	}

	md, err := os.ReadFile(filepath.Join(out, "day2-data.md")) //nolint:gosec // path under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	text := string(md)
	if !strings.HasPrefix(text, "local · ") || !strings.Contains(strings.SplitN(text, "\n", 2)[0], "GOMAXPROCS=") {
		t.Errorf("first line is not the local/CPU/GOMAXPROCS header: %q", strings.SplitN(text, "\n", 2)[0])
	}
	for _, h := range []string{
		"## 1. Volume", "## 2. Decode rate", "## 3. Per peer", "## 4. Noisy peers",
		"## 5. Peer selection", "## 6. Projection", "## 7. Incident visibility", "## 8. GO/NO-GO checklist",
	} {
		if !strings.Contains(text, "\n"+h+"\n") {
			t.Errorf("missing heading %q", h)
		}
	}
	for _, s := range []string{"DECISION: ____ (to be signed)", "Files missing (", "rib.20180424.1000.bz2**: file missing", "Fallback rule", "Budget check: one 6-hour ingest run", "IPv4 and IPv6 prefixes per selected peer in rib.20261128.0000", "excluding noisy peers, capped at 32"} {
		if !strings.Contains(text, s) {
			t.Errorf("report lacks %q", s)
		}
	}

	var rep day2Report
	b, err := os.ReadFile(filepath.Join(out, "raw", "day2", "day2-2026-11-28.json")) //nolint:gosec // path under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Where != "local" || rep.Volume.UpdateFiles != 3 || rep.Volume.RIBFiles != 1 || len(rep.Volume.Missing) != 93+11 {
		t.Errorf("volume = %+v, where %q", rep.Volume, rep.Where)
	}
	// Three copies of the 300-record fixture, decoded in file order.
	var ann, wd int
	for _, p := range rep.Peers {
		ann += p.Announcements
		wd += p.Withdrawals
	}
	if ann != 3*667 || wd != 3*39 {
		t.Errorf("announcements %d, withdrawals %d; want %d, %d", ann, wd, 3*667, 3*39)
	}
	if len(rep.Chosen) == 0 || len(rep.Chosen) > fallbackCap || len(rep.Checks) != 5 {
		t.Errorf("chosen %d peers, %d checks", len(rep.Chosen), len(rep.Checks))
	}

	var pj []peerJSON
	b, err = os.ReadFile(peers) //nolint:gosec // path under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &pj); err != nil {
		t.Fatal(err)
	}
	if len(pj) == 0 || len(pj) != len(rep.Chosen) {
		t.Fatalf("peers.json has %d peers, selected %d", len(pj), len(rep.Chosen))
	}
	for _, p := range rep.Peers {
		if p.Chosen && p.Noisy {
			t.Errorf("noisy peer selected: %+v", p)
		}
	}
	for i := 1; i < len(pj); i++ {
		if pj[i-1].ASN > pj[i].ASN {
			t.Fatalf("peers.json not sorted by ASN: %+v", pj)
		}
	}
}

// TestDay2AllFullFeed re-runs only the selection: the peers file is written,
// the report is not.
func TestDay2AllFullFeed(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "raw")
	rv := filepath.Join(root, "route-views2", "2026.11")
	copyFile(t, filepath.Join(fixtures, "updates-head.mrt"), filepath.Join(rv, "UPDATES", "updates.20261128.0000"))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	out, peers := filepath.Join(dir, "results"), filepath.Join(dir, "peers.json")
	args := []string{"day2", "-all-full-feed", "-root", root, "-day", "2026-11-28", "-out", out, "-peers", peers}
	if err := run(context.Background(), args, io.Discard, log); err == nil {
		t.Fatal("no RIB: want error")
	}
	copyFile(t, filepath.Join(fixtures, "rib-head.mrt"), filepath.Join(rv, "RIBS", "rib.20261128.0000"))
	var stdout bytes.Buffer
	if err := run(context.Background(), args, &stdout, log); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(peers) //nolint:gosec // path under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	var pj []peerJSON
	if err := json.Unmarshal(b, &pj); err != nil {
		t.Fatal(err)
	}
	if len(pj) == 0 || len(pj) > fallbackCap || !strings.Contains(stdout.String(), "all full-feed peers") {
		t.Errorf("%d peers, output:\n%s", len(pj), stdout.String())
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("results directory was written (err %v)", err)
	}
}

// TestSelectPeersForceFallback: above the E threshold the fallback applies
// only when forced.
func TestSelectPeersForceFallback(t *testing.T) {
	for _, force := range []bool{false, true} {
		var peers []*peerStat
		for i := range 12 {
			peers = append(peers, &peerStat{Addr: netip.AddrFrom4([4]byte{192, 0, 2, byte(i)}).String(),
				ASN: uint32(100 + i), IPv4: 1000, OriginChanges: fallbackE})
		}
		rep := &day2Report{}
		selectPeers(rep, peers, force)
		want := chosenPeers
		if force {
			want = len(peers)
		}
		if rep.Fallback != force || len(rep.PeersFile) != want {
			t.Errorf("force %v: fallback %v, %d peers, want %d", force, rep.Fallback, len(rep.PeersFile), want)
		}
	}
}

func TestRunUsage(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := run(context.Background(), nil, io.Discard, log); err == nil {
		t.Fatal("no subcommand: want error")
	}
	if err := run(context.Background(), []string{"day2"}, io.Discard, log); err == nil {
		t.Fatal("day2 without -day: want error")
	}
}
