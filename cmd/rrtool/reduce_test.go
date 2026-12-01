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
	args := []string{"reduce", "-root", root, "-collector", "route-views2", "-day", "2026-11-28", "-peers", peersPath}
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
