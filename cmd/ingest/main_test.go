package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	o, err := parse([]string{"full", "-from", "2026-11-07T00:00:00Z", "-to", "2026-11-08T00:00:00Z"})
	if err != nil || o.mode != "full" || !o.to.Equal(time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)) || o.windowDays != 28 {
		t.Fatalf("%+v, %v", o, err)
	}
	o, err = parse([]string{"incremental", "-upto", "2026-11-09T00:00:00Z", "-root", "x"})
	if err != nil || o.mode != "incremental" || o.root != "x" {
		t.Fatalf("%+v, %v", o, err)
	}
	for _, args := range [][]string{
		nil,
		{"rebuild"},
		{"full", "-from", "2026-11-08T00:00:00Z", "-to", "2026-11-07T00:00:00Z"},
		{"full", "-from", "2026-11-07T00:00:00Z"},
		{"incremental"},
		{"incremental", "-upto", "2026-11-09T00:00:00Z", "extra"},
		{"incremental", "-upto", "2026-11-09T00:00:00Z", "-window-days", "0"},
	} {
		if _, err := parse(args); err == nil {
			t.Errorf("%q: no error", args)
		}
	}
}

// TestRunNoData runs the command against an empty data root and store: Full
// fails for want of a table dump, Incremental for want of a manifest.
func TestRunNoData(t *testing.T) {
	dir := t.TempDir()
	peers := filepath.Join(dir, "peers.json")
	if err := os.WriteFile(peers, []byte(`[{"addr":"192.0.2.1","asn":64501}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"RR_STORE": "dir", "RR_DIR": filepath.Join(dir, "store"), "RR_PREFIX": "test"}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var out bytes.Buffer
	err := run(t.Context(), []string{"full", "-from", "2026-11-07T00:00:00Z", "-to", "2026-11-08T00:00:00Z",
		"-root", filepath.Join(dir, "raw"), "-peers", peers}, func(k string) string { return env[k] }, &out, log)
	if err == nil || !strings.Contains(err.Error(), "no table dump") {
		t.Fatalf("full: %v", err)
	}
	err = run(t.Context(), []string{"incremental", "-upto", "2026-11-08T00:00:00Z",
		"-root", filepath.Join(dir, "raw"), "-peers", peers}, func(k string) string { return env[k] }, &out, log)
	if err == nil || !strings.Contains(err.Error(), "no manifest") {
		t.Fatalf("incremental: %v", err)
	}
	if out.Len() != 0 && !json.Valid(out.Bytes()) {
		t.Fatalf("output %q", out.String())
	}
}
