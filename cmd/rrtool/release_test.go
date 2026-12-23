package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

func TestReleaseDays(t *testing.T) {
	from := time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC)
	got, err := releaseDays(from, from.AddDate(0, 0, 28), 4)
	if err != nil {
		t.Fatal(err)
	}
	var days []string
	for _, d := range got {
		days = append(days, d.Format("01-02"))
	}
	if want := []string{"11-07", "11-16", "11-25", "12-04"}; !slices.Equal(days, want) {
		t.Errorf("days %v, want %v", days, want)
	}
	if _, err := releaseDays(from, from.AddDate(0, 0, 3), 4); err == nil {
		t.Error("4 days of a 3-day window accepted")
	}
}

// TestOracleRelease runs a release check over replayTree's window as if it
// were one day, and reads the aggregate.
func TestOracleRelease(t *testing.T) {
	testutil.NoLeaks(t)
	root, _, peers, from, _ := replayTree(t)
	// A whole day of files: empty updates, and the first dump only.
	month := filepath.Join(root, "route-views2", "2026.11")
	if err := os.RemoveAll(month); err != nil {
		t.Fatal(err)
	}
	at := uint32(from.Unix()) //nolint:gosec // test time
	for h := 0; h < 24; h += 2 {
		writeFile(t, filepath.Join(month, "RIBS", "rib."+from.Add(time.Duration(h)*time.Hour).Format("20060102.1504")),
			ribFile(at+uint32(h*3600), map[byte][]ribPath{2: {{0, 100}}, 3: {{1, 300}}})) //nolint:gosec // small
	}
	for i := range 96 {
		writeFile(t, filepath.Join(month, "UPDATES", "updates."+from.Add(time.Duration(i)*15*time.Minute).Format("20060102.1504")))
	}
	lock := filepath.Join(t.TempDir(), "lock.json")
	writeFile(t, lock, []byte(`{"collector":"route-views2","windows":{"t":{"from":"2026-11-07T00:00:00Z","to":"2026-11-08T00:00:00Z"}}}`))
	out := filepath.Join(t.TempDir(), "results")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var stdout strings.Builder
	args := []string{"oracle", "-size", "1d", "-n", "3000", "-window", "t", "-lock", lock, "-root", root, "-peers", peers, "-out", out, "-decoders", "2"}
	if err := run(context.Background(), args, &stdout, log); err != nil {
		t.Fatalf("%v\n%s", err, stdout.String())
	}
	b, err := os.ReadFile(filepath.Join(out, "oracle.txt")) //nolint:gosec // temp test file
	if err != nil {
		t.Fatal(err)
	}
	line, _, _ := strings.Cut(string(b), "\n")
	for _, want := range []string{"local · ", " · full-size not run · ", " · 1-day n=3000 mismatches=0 wall=", " · seeds=full:none;1-day:1"} {
		if !strings.Contains(line, want) {
			t.Errorf("missing %q in %q", want, line)
		}
	}

	// -resume skips the window only when it is from the same commit: a test
	// binary records none, so give the saved line one that does not match.
	raw := filepath.Join(out, "raw", "oracle", rawDay)
	lines, err := readReleaseLines(raw)
	if err != nil || len(lines) != 1 {
		t.Fatalf("raw lines %v, %v", lines, err)
	}
	f := lines[0]
	if f["align"] != "ingest" || f["commit"] != "unrecorded" {
		t.Errorf("line %v", f)
	}
	if !f.matches("unrecorded", "ingest", 3000, 1) || f.matches("unrecorded", "stream", 3000, 1) ||
		f.matches("unrecorded", "ingest", 3001, 1) || f.matches("unrecorded", "ingest", 3000, 2) || f.matches("abc", "ingest", 3000, 1) {
		t.Errorf("matches is wrong for %v", f)
	}
	// Running again replaces the window's line, it does not add one.
	if err := run(context.Background(), append(args, "-resume"), &stdout, log); err != nil {
		t.Fatal(err)
	}
	if lines, err = readReleaseLines(raw); err != nil || len(lines) != 1 {
		t.Fatalf("raw lines after a second run %v, %v", lines, err)
	}
}
