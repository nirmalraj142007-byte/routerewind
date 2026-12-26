package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeReportFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil { //nolint:gosec // a path under t.TempDir
		t.Fatal(err)
	}
}

// coldLine is one valid iteration: a time to first byte of 4 s, of which the
// process took 2 s to load its index and the probe then 1 s to pass.
const coldLine = `{"label":"cloud","iteration":1,"valid":true,"started_at":"2026-12-25T16:01:00Z","finished_at":"2026-12-25T16:02:00Z","generation":7,"segment_bytes":1234567,"served_by_instance":"i1","request":{"sent_at":"2026-12-25T16:01:10Z","ttfb_ms":4000,"total_ms":4100},"coldload":{"read_ms":1500,"crc_ms":10,"lpm_ms":200,"forest_ms":0,"validate_ms":100,"load_ms":1900,"since_start_ms":2000,"prefixes":10,"events":20,"timestamp":"2026-12-25T16:01:13Z","revision":"rev-1"}}
`

// coldFixture writes a series of one valid and one warm iteration.
func coldFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeReportFile(t, filepath.Join(dir, "2026-12-25-cloud.jsonl"), coldLine+
		`{"label":"cloud","iteration":2,"valid":false,"reason":"warm: no coldload log since the request"}`+"\n")
	writeReportFile(t, filepath.Join(dir, "2026-12-25-probes-cloud.jsonl"),
		`{"timestamp":"2026-12-25T16:01:12Z","instance_id":"i1","path":"/readyz","status":503}
{"timestamp":"2026-12-25T16:01:14Z","instance_id":"i1","path":"/readyz","status":200}
{"timestamp":"2026-12-25T16:01:13.5Z","instance_id":"other","path":"/readyz","status":200}
`)
	writeReportFile(t, filepath.Join(dir, "trial", "20261225T150000Z-cloud.jsonl"),
		strings.Replace(coldLine, `"ttfb_ms":4000`, `"ttfb_ms":9000`, 1))
	return dir
}

func TestColdReport(t *testing.T) {
	s, err := readColdSeries(context.Background(), coldFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.records) != 2 || len(s.runs) != 1 {
		t.Fatalf("records %d, valid %d, want 2 and 1", len(s.records), len(s.runs))
	}
	if got := s.runs[0].probeWait; got != 1 {
		t.Errorf("probe wait %v s, want 1 (the first 200 of the same instance)", got)
	}
	if got := beforeStart(s.runs[0]); got != 1 {
		t.Errorf("before process start %v s, want 1", got)
	}
	report, err := s.report()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"The series is incomplete: 1 valid iterations of 10.",
		"Cold start p99 = 4.00 s over 1 cold starts",
		"**The dominant phase is the download of the segment** (p50 1.50 s",
		"| 1 | 16:01 | 7 | 4.00 | 1.50 | 10 | 200 | 100 | 2.00 | 1.00 | yes |",
		"no: warm: no coldload log since the request",
		"(9.00 s)", // the trial is named, and in no figure
		"1,234,567 bytes",
	} {
		if !strings.Contains(string(report), want) {
			t.Errorf("the report has no %q", want)
		}
	}
}

func TestSpreadOf(t *testing.T) {
	var runs []coldRun
	for i := 10; i > 0; i-- {
		runs = append(runs, coldRun{ttfb: float64(i)})
	}
	got := spreadOf(runs, func(r coldRun) float64 { return r.ttfb })
	if want := (spread{min: 1, median: 5.5, max: 10, p99: 10}); got != want {
		t.Errorf("spread %+v, want %+v", got, want)
	}
}
