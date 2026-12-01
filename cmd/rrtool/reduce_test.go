package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

func TestReduceOnFixtures(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "raw")
	updDir := filepath.Join(root, "route-views2", "2026.11", "UPDATES")
	upd := filepath.Join(fixtures, "updates-head.mrt")
	copyFile(t, upd, filepath.Join(updDir, "updates.20261128.0000"))
	copyFile(t, filepath.Join(fixtures, "updates-head.mrt.bz2"), filepath.Join(updDir, "updates.20261128.0015.bz2"))

	// Collect all distinct peers from the fixture so the reducer emits real changes.
	rc, err := mrt.Open(upd)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[mrt.PeerKey]bool{}
	var pj []peerJSON
	_, err = mrt.ReadUpdates(context.Background(), rc, func(u mrt.Update) error {
		if !seen[u.Peer] {
			seen[u.Peer] = true
			pj = append(pj, peerJSON{Addr: u.Peer.Addr.String(), ASN: u.Peer.ASN})
		}
		return nil
	}, nil)
	_ = rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(pj, func(a, b peerJSON) int {
		if a.ASN != b.ASN {
			return int(a.ASN) - int(b.ASN)
		}
		return strings.Compare(a.Addr, b.Addr)
	})
	if len(pj) > 32 {
		pj = pj[:32]
	}

	peersPath := filepath.Join(dir, "peers.json")
	b, err := json.Marshal(pj)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(peersPath, b, 0o600); err != nil { //nolint:gosec // temp test file
		t.Fatal(err)
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var out1, out2 bytes.Buffer
	out := filepath.Join(dir, "results")
	args := []string{"reduce", "-init-rib=false", "-resync-every-dump=false", "-root", root, "-collector", "route-views2",
		"-day", "2026-11-28", "-peers", peersPath, "-out", out}
	if err := run(context.Background(), args, &out1, log); err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if err := run(context.Background(), args, &out2, log); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if out1.String() != out2.String() {
		t.Fatalf("non-deterministic output:\n%s\nvs\n%s", out1.String(), out2.String())
	}

	text := out1.String()
	for _, want := range []string{
		"cold start, no RIB init: inflated by initial announcements",
		"changes emitted:",
		"distinct prefixes:",
		"interned sets:",
		"session resets:",
		"top 5 prefixes by changes:",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("output missing %q:\n%s", want, text)
		}
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("a cold run wrote results (err %v)", err)
	}
}

// TestReduceWithRIBs runs the aligned day on the 2018 fixtures: no dump before
// 10:00, the update fixture (all records at 11:00:00) under two names, and the
// same dump at 10:00, 12:00 and 14:00.
func TestReduceWithRIBs(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "raw")
	rv := filepath.Join(root, "route-views2", "2018.04")
	upd, rib := filepath.Join(fixtures, "updates-head.mrt"), filepath.Join(fixtures, "rib-head.mrt")
	copyFile(t, upd, filepath.Join(rv, "UPDATES", "updates.20180424.0945")) // before the first dump: not applied
	copyFile(t, upd, filepath.Join(rv, "UPDATES", "updates.20180424.1100"))
	copyFile(t, upd, filepath.Join(rv, "UPDATES", "updates.20180424.1200")) // its records are stamped 11:00 too
	for _, h := range []string{"1000", "1200", "1400"} {
		copyFile(t, rib, filepath.Join(rv, "RIBS", "rib.20180424."+h))
	}

	// Peers: those with the most entries in the RIB fixture.
	rc, err := mrt.Open(rib)
	if err != nil {
		t.Fatal(err)
	}
	n := map[mrt.PeerKey]int{}
	pfx := map[string]bool{}
	_, err = mrt.ReadRIB(context.Background(), rc, func(e mrt.RIBEntry) error { n[e.Peer]++; pfx[e.Prefix.String()] = true; return nil })
	_ = rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	var pj []peerJSON
	for k := range n {
		pj = append(pj, peerJSON{Addr: k.Addr.String(), ASN: k.ASN})
	}
	slices.SortFunc(pj, func(a, b peerJSON) int { return strings.Compare(a.Addr, b.Addr) })
	pj = pj[:reduce.MaxPeers]
	b, err := json.Marshal(pj)
	if err != nil {
		t.Fatal(err)
	}
	peersPath := filepath.Join(dir, "peers.json")
	if err := os.WriteFile(peersPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "results")
	report := filepath.Join(out, "day2-data.md")
	if err := os.MkdirAll(out, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(report, []byte("local · test\n\nDECISION: GO\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	args := []string{"reduce", "-root", root, "-day", "2018-04-24", "-peers", peersPath, "-out", out}
	var texts, reports []string
	for range 2 {
		var stdout bytes.Buffer
		if err := run(context.Background(), args, &stdout, log); err != nil {
			t.Fatal(err)
		}
		md, err := os.ReadFile(report) //nolint:gosec // path under t.TempDir()
		if err != nil {
			t.Fatal(err)
		}
		texts, reports = append(texts, stdout.String()), append(reports, string(md))
	}
	if texts[0] != texts[1] || reports[0] != reports[1] {
		t.Fatalf("second run differs:\n%s\nvs\n%s", reports[0], reports[1])
	}
	if !strings.HasPrefix(reports[0], "local · test\n\nDECISION: GO\n\n"+phase3Heading+"\n") || strings.Count(reports[0], phase3Heading) != 1 {
		t.Errorf("report:\n%s", reports[0])
	}
	for _, want := range []string{"| rib.20180424.1200 |", "| rib.20180424.1400 |", "| all dumps |", "projected 28-day E"} {
		if !strings.Contains(reports[0], want) {
			t.Errorf("report lacks %q:\n%s", want, reports[0])
		}
	}

	var res reduceResult
	b, err = os.ReadFile(filepath.Join(out, "raw", "reduce", "reduce-2018-04-24.json")) //nolint:gosec // path under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &res); err != nil {
		t.Fatal(err)
	}
	if res.Where != "local" || res.From != "2018-04-24T10:00:00Z" || res.UpdateFiles != 2 || res.DroppedBefore+res.DroppedAfter != 0 {
		t.Errorf("window: %+v", res)
	}
	if res.Baseline == 0 || res.Baseline > len(pfx) || res.Changes == 0 || len(res.Dumps) != 2 || len(res.Dumps[0].PerPeer) != len(pj) {
		t.Errorf("baseline %d, changes %d, dumps %d", res.Baseline, res.Changes, len(res.Dumps))
	}
	// All updates are stamped 11:00, so the 12:00 resync finds drift and, with
	// nothing after it, the 14:00 dump agrees fully.
	if d := res.Dumps; d[0].Equal == 0 || d[0].Agreement >= 1 || d[1].Agreement != 1 || res.ResyncChanges == 0 {
		t.Errorf("dumps %+v %+v, resync changes %d", d[0].driftCounts, d[1].driftCounts, res.ResyncChanges)
	}

	// A truncated dump is not applied; as the init dump it is fatal.
	trunc, err := os.ReadFile(rib) //nolint:gosec // test fixture path
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rv, "RIBS", "rib.20180424.1400"), trunc[:len(trunc)-10], 0o600); err != nil { //nolint:gosec // path under t.TempDir()
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	if err := run(context.Background(), args, &stdout, log); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "dump skipped:      rib.20180424.1400") {
		t.Errorf("truncated dump not reported:\n%s", stdout.String())
	}
	if err := os.WriteFile(filepath.Join(rv, "RIBS", "rib.20180424.1000"), trunc[:len(trunc)-10], 0o600); err != nil { //nolint:gosec // path under t.TempDir()
		t.Fatal(err)
	}
	if err := run(context.Background(), args, io.Discard, log); err == nil {
		t.Error("truncated init dump: want error")
	}
}

func TestReplaceSection(t *testing.T) {
	const h = "## X"
	for _, tc := range []struct{ doc, want string }{
		{"", "## X\nnew\n"},
		{"a\n", "a\n\n## X\nnew\n"},
		{"a\n\n## X\nold\n", "a\n\n## X\nnew\n"},
		{"a\n\n## X\nold\n\n## Y\nb\n", "a\n\n## X\nnew\n\n## Y\nb\n"},
	} {
		if got := replaceSection(tc.doc, h, "## X\nnew\n"); got != tc.want {
			t.Errorf("replaceSection(%q) = %q, want %q", tc.doc, got, tc.want)
		}
	}
}

func TestReduceErrors(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := run(context.Background(), []string{"reduce"}, io.Discard, log); err == nil {
		t.Fatal("missing -day: want error")
	}
	if err := run(context.Background(), []string{"reduce", "-day", "bad-date"}, io.Discard, log); err == nil {
		t.Fatal("bad -day: want error")
	}
	if err := run(context.Background(), []string{"reduce", "-root", t.TempDir(), "-day", "2026-11-28", "-peers", "data/peers.json"}, io.Discard, log); err == nil {
		t.Fatal("missing data: want error")
	}
}
