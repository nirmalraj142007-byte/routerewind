package main

// rrtool coldreport: results/coldstart.md from the cold-start series that
// scripts/coldstart.sh recorded (R34, R55).
//
//	rrtool coldreport [-dir results/raw/coldstart] [-out results/coldstart.md]
//
// It reads the newest <date>-cloud.jsonl of -dir (one record an iteration) and
// the <date>-probes-cloud.jsonl beside it (the server's log lines, for the wait
// between the loaded index and the first passing startup probe). Trial runs,
// under -dir/trial, are not counted.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	coldTargetS    = 6.0 // R34
	coldWantRuns   = 10  // R55
	coldProbeS     = 2   // the /readyz startup probe period of scripts/deploy.sh
	ingestEveryHrs = 6
)

type coldRecord struct {
	Label        string `json:"label"`
	Series       string `json:"series"`
	Iteration    int    `json:"iteration"`
	Trial        bool   `json:"trial"`
	Valid        bool   `json:"valid"`
	Reason       string `json:"reason"`
	StartedAt    string `json:"started_at"`
	FinishedAt   string `json:"finished_at"`
	Generation   uint64 `json:"generation"`
	SegmentBytes int64  `json:"segment_bytes"`
	Instance     string `json:"served_by_instance"`
	Request      *struct {
		SentAt  string  `json:"sent_at"`
		TTFBMs  float64 `json:"ttfb_ms"`
		TotalMs float64 `json:"total_ms"`
	} `json:"request"`
	Load *struct {
		ReadMs       float64   `json:"read_ms"`
		CRCMs        float64   `json:"crc_ms"`
		LPMMs        float64   `json:"lpm_ms"`
		ForestMs     float64   `json:"forest_ms"`
		ValidateMs   float64   `json:"validate_ms"`
		LoadMs       float64   `json:"load_ms"`
		SinceStartMs float64   `json:"since_start_ms"`
		Prefixes     int       `json:"prefixes"`
		Events       int       `json:"events"`
		Timestamp    time.Time `json:"timestamp"`
		Revision     string    `json:"revision"`
	} `json:"coldload"`
}

type probeLine struct {
	Timestamp time.Time `json:"timestamp"`
	Instance  string    `json:"instance_id"`
	Path      string    `json:"path"`
	Status    int       `json:"status"`
}

// coldRun is one valid iteration, in seconds unless named otherwise.
type coldRun struct {
	coldRecord
	sent                                 time.Time
	ttfb, total, download, load, started float64
	forest                               float64 // forest load and validation
	probeWait                            float64 // NaN without the server's log lines
}

type coldSeries struct {
	file, probeFile, trialNote string
	records                    []coldRecord
	runs                       []coldRun // the valid ones
}

func runColdReport(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("coldreport", flag.ContinueOnError)
	dir := fs.String("dir", "results/raw/coldstart", "directory of the cold-start series")
	out := fs.String("out", "results/coldstart.md", "report to write")
	if err := fs.Parse(args); err != nil {
		return err
	}
	s, err := readColdSeries(ctx, *dir)
	if err != nil {
		return err
	}
	report, err := s.report()
	if err != nil {
		return err
	}
	if err := os.WriteFile(*out, report, 0o644); err != nil { //nolint:gosec // a public report
		return fmt.Errorf("coldreport: %w", err)
	}
	_, err = fmt.Fprintf(stdout, "wrote %s: %d valid of %d iterations (series of %d)\n", *out, len(s.runs), len(s.records), coldWantRuns)
	if err != nil {
		return fmt.Errorf("coldreport: %w", err)
	}
	return nil
}

// readJSONLines decodes every line of path into a T.
func readJSONLines[T any](ctx context.Context, path string) ([]T, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.Open(path) //nolint:gosec // an evidence file the operator names
	if err != nil {
		return nil, fmt.Errorf("open: %w", err)
	}
	defer func() { _ = f.Close() }()
	var out []T
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for n := 1; sc.Scan(); n++ {
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		var v T
		if err := json.Unmarshal(sc.Bytes(), &v); err != nil {
			return nil, fmt.Errorf("%s line %d: %w", path, n, err)
		}
		out = append(out, v)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return out, nil
}

func readColdSeries(ctx context.Context, dir string) (*coldSeries, error) {
	all, err := filepath.Glob(filepath.Join(dir, "*-cloud.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("coldreport: %w", err)
	}
	files := slices.DeleteFunc(all, func(p string) bool { return strings.HasSuffix(p, "-probes-cloud.jsonl") })
	if len(files) == 0 {
		return nil, fmt.Errorf("coldreport: no series in %s", dir)
	}
	slices.Sort(files)
	s := &coldSeries{file: files[len(files)-1]}
	s.probeFile = strings.TrimSuffix(s.file, "-cloud.jsonl") + "-probes-cloud.jsonl"
	if s.records, err = readJSONLines[coldRecord](ctx, s.file); err != nil {
		return nil, fmt.Errorf("coldreport: %w", err)
	}
	probes, err := readJSONLines[probeLine](ctx, s.probeFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("coldreport: %w", err)
	}
	for _, r := range s.records {
		if !r.Valid || r.Trial {
			continue
		}
		if r.Request == nil || r.Load == nil {
			return nil, fmt.Errorf("coldreport: %s iteration %d is marked valid but has no request or load", s.file, r.Iteration)
		}
		sent, err := time.Parse(time.RFC3339Nano, r.Request.SentAt)
		if err != nil {
			return nil, fmt.Errorf("coldreport: iteration %d sent_at: %w", r.Iteration, err)
		}
		run := coldRun{
			coldRecord: r, sent: sent,
			ttfb: r.Request.TTFBMs / 1000, total: r.Request.TotalMs / 1000,
			download: r.Load.ReadMs / 1000, load: r.Load.LoadMs / 1000, started: r.Load.SinceStartMs / 1000,
			forest:    r.Load.ForestMs + r.Load.ValidateMs,
			probeWait: probeWait(probes, r.Instance, r.Load.Timestamp),
		}
		s.runs = append(s.runs, run)
	}
	if len(s.runs) == 0 {
		return nil, fmt.Errorf("coldreport: %s holds no valid iteration", s.file)
	}
	trials, err := filepath.Glob(filepath.Join(dir, "trial", "*-cloud.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("coldreport: %w", err)
	}
	for _, p := range trials {
		recs, err := readJSONLines[coldRecord](ctx, p)
		if err != nil {
			return nil, fmt.Errorf("coldreport: %w", err)
		}
		for _, r := range recs {
			if r.Request != nil {
				s.trialNote = fmt.Sprintf("One trial iteration before the series (%.2f s) is in `%s/` and is not counted.",
					r.Request.TTFBMs/1000, filepath.ToSlash(filepath.Dir(p)))
			}
		}
	}
	return s, nil
}

// probeWait is the seconds from the load's log line to the first /readyz that
// answered 200 on the same instance, NaN if the log lines hold none.
func probeWait(probes []probeLine, instance string, loaded time.Time) float64 {
	var first time.Time
	for _, p := range probes {
		if p.Instance == instance && p.Path == "/readyz" && p.Status == 200 && !p.Timestamp.Before(loaded) &&
			(first.IsZero() || p.Timestamp.Before(first)) {
			first = p.Timestamp
		}
	}
	if first.IsZero() {
		return math.NaN()
	}
	return first.Sub(loaded).Seconds()
}

// spread is the smallest, middle and largest of v, and its nearest-rank p99.
// NaNs are left out; with none left, all four are NaN.
type spread struct{ min, median, max, p99 float64 }

func spreadOf(runs []coldRun, f func(coldRun) float64) spread {
	var v []float64
	for _, r := range runs {
		if x := f(r); !math.IsNaN(x) {
			v = append(v, x)
		}
	}
	if len(v) == 0 {
		n := math.NaN()
		return spread{n, n, n, n}
	}
	slices.Sort(v)
	return spread{
		min:    v[0],
		median: (v[(len(v)-1)/2] + v[len(v)/2]) / 2,
		max:    v[len(v)-1],
		p99:    v[max(int(math.Ceil(0.99*float64(len(v))))-1, 0)],
	}
}

func num(x float64, decimals int) string {
	if math.IsNaN(x) {
		return "n/a"
	}
	return strconv.FormatFloat(x, 'f', decimals, 64)
}

func pick(ok bool, yes, no string) string {
	if ok {
		return yes
	}
	return no
}

// beforeStart is the seconds of a run before the server process started: the
// time to first byte less the two parts the server's logs give.
func beforeStart(r coldRun) float64 { return r.ttfb - r.started - r.probeWait }

func (s *coldSeries) report() ([]byte, error) {
	var b bytes.Buffer
	w := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }
	n := len(s.runs)
	first, last := s.runs[0], s.runs[n-1]
	lastEnd, err := time.Parse(time.RFC3339, last.FinishedAt)
	if err != nil {
		return nil, fmt.Errorf("coldreport: finished_at: %w", err)
	}
	firstStart, err := time.Parse(time.RFC3339, first.StartedAt)
	if err != nil {
		return nil, fmt.Errorf("coldreport: started_at: %w", err)
	}
	ttfb := spreadOf(s.runs, func(r coldRun) float64 { return r.ttfb })
	total := spreadOf(s.runs, func(r coldRun) float64 { return r.total })
	download := spreadOf(s.runs, func(r coldRun) float64 { return r.download })
	load := spreadOf(s.runs, func(r coldRun) float64 { return r.load })
	crc := spreadOf(s.runs, func(r coldRun) float64 { return r.Load.CRCMs })
	lpm := spreadOf(s.runs, func(r coldRun) float64 { return r.Load.LPMMs })
	forest := spreadOf(s.runs, func(r coldRun) float64 { return r.forest })
	started := spreadOf(s.runs, func(r coldRun) float64 { return r.started })
	wait := spreadOf(s.runs, func(r coldRun) float64 { return r.probeWait })
	before := spreadOf(s.runs, beforeStart)

	w("# Cold starts (R34, R55, V23)\n\n")
	w("`cloud`: server Cloud Run service `rewind` in us-central1 (revision `%s`: 1 vCPU, 1 GiB, min instances 0,\n", first.Load.Revision)
	w("startup CPU boost, `/readyz` startup probe every %d s); client the Cloud Run job `k6-load` in us-central1. %s,\n",
		coldProbeS, firstStart.Format(time.DateOnly))
	w("%s to %s UTC. Raw records: `%s`; the server log lines behind the probe\ntimes: `%s`.\n\n",
		firstStart.Format("15:04"), lastEnd.Format("15:04"), filepath.ToSlash(s.file), filepath.ToSlash(s.probeFile))

	w("## Result\n\n")
	if n < coldWantRuns {
		w("**The series is incomplete: %d valid iterations of %d.** ", n, coldWantRuns)
	}
	w("**Cold start p99 = %s s over %d cold starts (p50 %s s). The target (R34: at most %.0f s) is %s.** With %d samples the p99 is the\nlargest one.\n\n",
		num(ttfb.p99, 2), n, num(ttfb.median, 2), coldTargetS, pick(ttfb.p99 <= coldTargetS, "met", "missed"), n)
	w("| Seconds | min | p50 | p99 | max |\n| --- | --- | --- | --- | --- |\n")
	for _, row := range []struct {
		name string
		v    spread
	}{{"Time to first byte", ttfb}, {"Whole request, DNS, connect and TLS included", total}} {
		w("| %s | %s | %s | %s | %s |\n", row.name, num(row.v.min, 2), num(row.v.median, 2), num(row.v.p99, 2), num(row.v.max, 2))
	}
	if n == len(s.records) {
		w("\nAll %d are valid, none left out.\n\n", n)
	} else {
		w("\n%d of %d iterations are valid; the others are listed below with their reason and left out of the figures.\n\n", n, len(s.records))
	}

	w("## Method\n\n")
	w("`scripts/coldstart.sh`, %d iterations, each started at least 20 minutes after the previous one finished:\n\n", coldWantRuns)
	w("1. Wait until Cloud Monitoring reports 0 instances in two readings 60 s apart.\n")
	w("2. Run `k6-load` with `cold.js`: one `GET /v1/lookup` for the state 24 hours earlier. k6 runs in the region, so the\n")
	w("   time does not include a user's distance to us-central1.\n")
	w("3. Read the `coldload` and request log lines. An iteration counts only if the answer was 200 and came from the instance\n")
	w("   that logged the load, and that process started after the request was sent.\n\n")
	if s.trialNote != "" {
		w("%s\n\n", s.trialNote)
	}

	w("## The four parts of the load\n\n")
	w("| | min | p50 | max |\n| --- | --- | --- | --- |\n")
	w("| Download from Cloud Storage into the arrays (read, s) | %s | %s | %s |\n", num(download.min, 2), num(download.median, 2), num(download.max, 2))
	w("| CRC verify (ms) | %s | %s | %s |\n", num(crc.min, 0), num(crc.median, 0), num(crc.max, 0))
	w("| bart rebuild (lpm, ms) | %s | %s | %s |\n", num(lpm.min, 0), num(lpm.median, 0), num(lpm.max, 0))
	w("| Forest load and validation (ms) | %s | %s | %s |\n", num(forest.min, 0), num(forest.median, 0), num(forest.max, 0))
	w("| Load, start to finish (s) | %s | %s | %s |\n\n", num(load.min, 2), num(load.median, 2), num(load.max, 2))
	w("The forest is stored in the segment, so it is read with the download and not rebuilt (`forest_ms` = 0). What remains of\n")
	w("\"forest load\" is the validation of every index invariant, the forest's included.\n\n")

	w("## Where the whole time goes\n\n")
	w("| Seconds | min | p50 | max |\n| --- | --- | --- | --- |\n")
	for _, row := range []struct {
		name string
		v    spread
	}{
		{"Request sent to server process start (derived)", before},
		{"Process start to index loaded", started},
		{"Index loaded to first passing startup probe", wait},
	} {
		w("| %s | %s | %s | %s |\n", row.name, num(row.v.min, 2), num(row.v.median, 2), num(row.v.max, 2))
	}
	w("\nThe first row is the time to first byte less the other two, so it holds instance scheduling, container start and the\n")
	w("request itself. Medians of parts do not add up exactly to the median of the whole.\n\n")

	phases := []struct {
		name string
		s    float64
	}{
		{"the download of the segment", download.median},
		{"the wait for the startup probe", wait.median},
		{"the time before the server process starts", before.median},
		{"the bart rebuild", lpm.median / 1000},
		{"the forest validation", forest.median / 1000},
		{"the CRC verify", crc.median / 1000},
	}
	slices.SortStableFunc(phases, func(a, b struct {
		name string
		s    float64
	}) int {
		switch {
		case a.s > b.s:
			return -1
		case a.s < b.s:
			return 1
		}
		return 0
	})
	w("**The dominant phase is %s** (p50 %s s, %s%% of the p50 time to first byte), then %s\n(%s s) and %s (%s s). Inside the load itself the download is %s%% (medians).\n\n",
		phases[0].name, num(phases[0].s, 2), num(100*phases[0].s/ttfb.median, 0), phases[1].name, num(phases[1].s, 2),
		phases[2].name, num(phases[2].s, 2), num(100*download.median/load.median, 0))
	if !math.IsNaN(wait.median) {
		w("About %s%% of a cold start (medians) is a loaded server waiting for the next startup probe. The probe period stays at\n",
			num(math.Round(10*wait.median/ttfb.median)*10, 0))
		w("%d s, since the target is %s.\n\n", coldProbeS, pick(ttfb.p99 <= coldTargetS, "met", "missed"))
		w("**Future work:** try a 1 s startup probe period and run the series again. Its effect on cold-start time has not been\nmeasured.\n\n")
	}

	s.iterations(w)

	w("## Limits\n\n")
	w("- Ten samples from one evening in one region. They say little about the tail beyond the largest.\n")
	w("- One request type, a single point lookup, on a service with no other traffic. A second instance starting under load\n  is not measured.\n")
	w("- Memory is not measured here; the load test measures it (`results/load.md`, R35).\n")
	return b.Bytes(), nil
}

// iterations writes the table of every iteration, with the generations it saw.
func (s *coldSeries) iterations(w func(string, ...any)) {
	w("## The %d iterations\n\n", len(s.records))
	seen := map[uint64]bool{}
	var notes []string
	for _, r := range s.runs {
		if seen[r.Generation] {
			continue
		}
		seen[r.Generation] = true
		note := fmt.Sprintf("Generation %d", r.Generation)
		if len(seen) > 1 {
			// The ingest that published it: the last one on schedule before it
			// was first loaded.
			at := r.sent.UTC().Truncate(ingestEveryHrs * time.Hour)
			note += fmt.Sprintf(", published by the %s UTC ingest during the series", at.Format("15:04"))
		}
		notes = append(notes, fmt.Sprintf("%s: %s bytes, %s prefixes, %s events.",
			note, commas(r.SegmentBytes), commas(int64(r.Load.Prefixes)), commas(int64(r.Load.Events))))
	}
	w("%s\n\n", strings.Join(notes, "\n"))
	w("| # | Sent (UTC) | Gen | TTFB (s) | Download (s) | CRC (ms) | bart (ms) | Forest + validate (ms) | Loaded after start (s) | Probe wait (s) | Valid |\n")
	w("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	runs := s.runs
	for _, r := range s.records {
		if len(runs) > 0 && runs[0].Iteration == r.Iteration {
			v := runs[0]
			runs = runs[1:]
			w("| %d | %s | %d | %s | %s | %s | %s | %s | %s | %s | yes |\n",
				v.Iteration, v.sent.UTC().Format("15:04"), v.Generation, num(v.ttfb, 2), num(v.download, 2), num(v.Load.CRCMs, 0),
				num(v.Load.LPMMs, 0), num(v.forest, 0), num(v.started, 2), num(v.probeWait, 2))
			continue
		}
		w("| %d | n/a | n/a | n/a | n/a | n/a | n/a | n/a | n/a | n/a | no: %s |\n", r.Iteration, r.Reason)
	}
	w("\n")
}

// commas writes n with a comma between each three digits.
func commas(n int64) string {
	s := strconv.FormatInt(n, 10)
	start := 0
	if n < 0 {
		start = 1
	}
	for i := len(s) - 3; i > start; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
