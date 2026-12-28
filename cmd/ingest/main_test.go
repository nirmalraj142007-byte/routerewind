package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	o, err := parse([]string{"full", "-from", "2026-11-07T00:00:00Z", "-to", "2026-11-08T00:00:00Z"}, false)
	if err != nil || o.mode != "full" || !o.to.Equal(time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)) || o.windowDays != 28 {
		t.Fatalf("%+v, %v", o, err)
	}
	o, err = parse([]string{"incremental", "-upto", "2026-11-09T00:00:00Z", "-root", "x"}, false)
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
		if _, err := parse(args, false); err == nil {
			t.Errorf("%q: no error", args)
		}
	}

	// Job mode: incremental only, streamed, -upto optional, bounded span.
	o, err = parse([]string{"incremental", "-decoders=4"}, true)
	if err != nil || !o.upTo.IsZero() || o.source != "http" || o.peersPath != jobPeers || o.maxSpan != jobMaxSpan || o.budget != jobBudget || o.pipe.Decoders != 4 {
		t.Fatalf("job: %+v, %v", o, err)
	}
	for _, args := range [][]string{
		{"full", "-from", "2026-11-07T00:00:00Z", "-to", "2026-11-08T00:00:00Z"},
		{"incremental", "-source", "dir"},
		{"incremental", "-max-span", "-1h"},
	} {
		if _, err := parse(args, true); err == nil {
			t.Errorf("job %q: no error", args)
		}
	}
}

// TestRunJob: in job mode the end of the window comes from the archive
// listing; without a manifest the run fails (exit 1) and publishes nothing.
func TestRunJob(t *testing.T) {
	dir := t.TempDir()
	peers := filepath.Join(dir, "peers.json")
	if err := os.WriteFile(peers, []byte(`[{"addr":"192.0.2.1","asn":64501}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bgpdata/2026.12/UPDATES/" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `<a href="updates.20261212.0945.bz2">x</a>`)
	}))
	defer srv.Close()
	env := map[string]string{"RR_JOB": "1", "RR_STORE": "dir", "RR_DIR": filepath.Join(dir, "store"), "RR_PREFIX": "test"}
	var logs, out bytes.Buffer
	sy := sys{getenv: func(k string) string { return env[k] }, stdout: &out,
		log: slog.New(slog.NewJSONHandler(&logs, nil)), archive: srv.URL,
		now: func() time.Time { return time.Date(2026, 12, 12, 10, 7, 0, 0, time.UTC) }}
	err := run(t.Context(), []string{"incremental", "-peers", peers}, sy)
	if err == nil || !strings.Contains(err.Error(), "no manifest") {
		t.Fatalf("job on an empty store: %v", err)
	}
	if !strings.Contains(logs.String(), `"upto":"2026-12-12T10:00:00Z"`) {
		t.Errorf("upto not from the listing: %s", logs.String())
	}
	if out.Len() != 0 {
		t.Errorf("output %q", out.String())
	}
	if err := run(t.Context(), []string{"full", "-from", "2026-11-07T00:00:00Z", "-to", "2026-11-08T00:00:00Z"}, sy); err == nil {
		t.Error("job ran full")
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
	sy := sys{getenv: func(k string) string { return env[k] }, stdout: &out, log: log, now: time.Now}
	err := run(t.Context(), []string{"full", "-from", "2026-11-07T00:00:00Z", "-to", "2026-11-08T00:00:00Z",
		"-root", filepath.Join(dir, "raw"), "-peers", peers}, sy)
	if err == nil || !strings.Contains(err.Error(), "no table dump") {
		t.Fatalf("full: %v", err)
	}
	err = run(t.Context(), []string{"incremental", "-upto", "2026-11-08T00:00:00Z",
		"-root", filepath.Join(dir, "raw"), "-peers", peers}, sy)
	if err == nil || !strings.Contains(err.Error(), "no manifest") {
		t.Fatalf("incremental: %v", err)
	}
	if out.Len() != 0 && !json.Valid(out.Bytes()) {
		t.Fatalf("output %q", out.String())
	}
}

func TestParseArchiveBase(t *testing.T) {
	upto := []string{"incremental", "-upto", "2026-11-09T00:00:00Z"}
	with := func(more ...string) []string { return append(slices.Clone(upto), more...) }
	o, err := parse(with("-source", "http", "-archive-base", "http://127.0.0.1:9099/"), false)
	if err != nil || o.archiveBase != "http://127.0.0.1:9099" {
		t.Fatalf("%+v, %v", o, err)
	}
	for _, args := range [][]string{
		with("-archive-base", "http://127.0.0.1:9099"), // -source dir
		with("-source", "http", "-archive-base", "127.0.0.1:9099"),
		with("-source", "http", "-archive-base", "ftp://x"),
	} {
		if _, err := parse(args, false); err == nil {
			t.Errorf("%q: no error", args)
		}
	}
}
