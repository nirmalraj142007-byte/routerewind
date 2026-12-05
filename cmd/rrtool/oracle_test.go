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

// TestOracleOnFixtures runs the subcommand on the 2018 fixtures: the same dump
// at 10:00 and 12:00, the updates (all records at 11:00:00) between them.
func TestOracleOnFixtures(t *testing.T) {
	dir := t.TempDir()
	root, out := filepath.Join(dir, "raw"), filepath.Join(dir, "results")
	rv := filepath.Join(root, "route-views2", "2018.04")
	upd := filepath.Join(fixtures, "updates-head.mrt")
	copyFile(t, upd, filepath.Join(rv, "UPDATES", "updates.20180424.1100"))
	for _, h := range []string{"1000", "1200"} {
		copyFile(t, filepath.Join(fixtures, "rib-head.mrt"), filepath.Join(rv, "RIBS", "rib.20180424."+h))
	}

	rc, err := mrt.Open(upd)
	if err != nil {
		t.Fatal(err)
	}
	var pj []peerJSON
	_, err = mrt.ReadUpdates(context.Background(), rc, func(u mrt.Update) error {
		if p := (peerJSON{Addr: u.Peer.Addr.String(), ASN: u.Peer.ASN}); !slices.Contains(pj, p) && len(pj) < 32 {
			pj = append(pj, p)
		}
		return nil
	}, nil)
	_ = rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(pj)
	if err != nil {
		t.Fatal(err)
	}
	peersPath := filepath.Join(dir, "peers.json")
	if err := os.WriteFile(peersPath, b, 0o600); err != nil {
		t.Fatal(err)
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var stdout bytes.Buffer
	args := []string{"oracle", "-root", root, "-day", "2018-04-24", "-peers", peersPath, "-out", out, "-n", "2000", "-seed", "7", "-workers", "2"}
	if err := run(context.Background(), args, &stdout, log); err != nil {
		t.Fatalf("%v\n%s", err, stdout.String())
	}
	line, err := os.ReadFile(filepath.Join(out, "raw", "oracle", "2018-04-24-local.txt")) //nolint:gosec // temp test file
	if err != nil {
		t.Fatal(err)
	}
	if string(line) != stdout.String() {
		t.Errorf("wrote %q, printed %q", line, stdout.String())
	}
	if !strings.HasPrefix(string(line), "local · ") {
		t.Errorf("not labelled local: %q", line)
	}
	for _, want := range []string{" · day=2018-04-24 · E=", " · n=2000 · seed=7 · mismatches=0 · oracle_wall=", " · index_wall=",
		"struct=B0' · n=2000 · seed=7 · mismatches=0", "struct=B2b k=1000 · n=2000 · seed=7 · mismatches=0",
		"struct=B2b k=10000 · n=2000 · seed=7 · mismatches=0", "struct=B2 · n=2000 · seed=7 · mismatches=0", " · GOMAXPROCS="} {
		if !strings.Contains(string(line), want) {
			t.Errorf("missing %q in %q", want, line)
		}
	}
}

func TestOracleErrors(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, args := range [][]string{
		{},
		{"-day", "2018-04-24", "extra"},
		{"-day", "2018-04-24", "-n", "0"},
		{"-day", "2018-04-24", "-workers", "0"},
		{"-day", "yesterday"},
		{"-day", "2018-04-24", "-root", t.TempDir(), "-peers", "does-not-exist.json"},
	} {
		if err := run(context.Background(), append([]string{"oracle"}, args...), io.Discard, log); err == nil {
			t.Errorf("%v: want error", args)
		}
	}
}
