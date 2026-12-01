package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/segment"
)

// TestBuildOnFixtures builds a segment from the 2018 fixtures, twice, and
// loads it.
func TestBuildOnFixtures(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "raw")
	rv := filepath.Join(root, "route-views2", "2018.04")
	copyFile(t, filepath.Join(fixtures, "updates-head.mrt"), filepath.Join(rv, "UPDATES", "updates.20180424.1100"))
	dump := filepath.Join(fixtures, "rib-head.mrt")
	copyFile(t, dump, filepath.Join(rv, "RIBS", "rib.20180424.1000"))

	// A peer of the dump, so that the baseline is not empty.
	rc, err := mrt.Open(dump)
	if err != nil {
		t.Fatal(err)
	}
	var pj []peerJSON
	_, err = mrt.ReadRIB(context.Background(), rc, func(e mrt.RIBEntry) error {
		if len(pj) == 0 {
			pj = append(pj, peerJSON{Addr: e.Peer.Addr.String(), ASN: e.Peer.ASN})
		}
		return nil
	})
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
	build := func(name string) (string, []byte) {
		t.Helper()
		out := filepath.Join(dir, "store", "segments", "local", name)
		var stdout bytes.Buffer
		// From the middle of a file, in another zone: the window starts at 10:00 UTC.
		args := []string{"build", "-root", root, "-from", "2018-04-24T11:07:00+02:00", "-to", "2018-04-24T12:00:00Z", "-peers", peersPath, "-out", out}
		if err := run(context.Background(), args, &stdout, log); err != nil {
			t.Fatalf("%v\n%s", err, stdout.String())
		}
		b, err := os.ReadFile(out) //nolint:gosec // temp test file
		if err != nil {
			t.Fatal(err)
		}
		return stdout.String(), b
	}
	stdout, seg := build("a.rrwd")
	sum := sha256.Sum256(seg)
	for _, want := range []string{"gen:     1\n", "E:  ", "P:  ", "prefixes ", "gaps ", "total: ", "sha256:  " + hex.EncodeToString(sum[:6]) + "\n"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("missing %q in\n%s", want, stdout)
		}
	}
	ix, _, err := segment.Load(context.Background(), bytes.NewReader(seg), int64(len(seg)))
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2018, 4, 24, 10, 0, 0, 0, time.UTC)
	if ix.Gen != 1 || ix.Base != from.Unix() || ix.End != from.Add(2*time.Hour).Unix() || len(ix.Ev) == 0 {
		t.Errorf("gen %d, window [%d, %d), %d events", ix.Gen, ix.Base, ix.End, len(ix.Ev))
	}
	if _, again := build("b.rrwd"); !bytes.Equal(again, seg) {
		t.Error("a second build differs")
	}
	entries, err := os.ReadDir(filepath.Join(dir, "store", "segments", "local"))
	if err != nil || len(entries) != 2 {
		t.Errorf("left behind: %v, %v", entries, err)
	}
}

func TestBuildErrors(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()
	out := filepath.Join(dir, "x.rrwd")
	const a, b = "2018-04-24T00:00:00Z", "2018-04-25T00:00:00Z"
	for _, args := range [][]string{
		{},
		{"-from", a, "-to", b},
		{"-from", a, "-out", out},
		{"-from", "2018-04-24", "-to", b, "-out", out},
		{"-from", b, "-to", a, "-out", out},
		{"-from", a, "-to", a, "-out", out},
		{"-from", a, "-to", b, "-out", out, "extra"},
		{"-from", a, "-to", b, "-out", out, "-peers", "does-not-exist.json"},
		{"-from", a, "-to", b, "-out", out, "-peers", "../../data/peers.json", "-root", dir},
	} {
		if err := run(context.Background(), append([]string{"build"}, args...), io.Discard, log); err == nil {
			t.Errorf("%v: want error", args)
		}
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("a failed build left a segment")
	}
}
