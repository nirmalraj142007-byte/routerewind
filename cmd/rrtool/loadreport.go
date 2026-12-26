package main

// rrtool loadreport: results/load.md from the files scripts/loadtest.sh saved
// (blueprint §10; R32, R33, R35, R39, R54, R73).
//
//	rrtool loadreport [-dir results/raw/k6] [-out results/load.md] [-coldstart results/raw/coldstart]
//
// A run is the four files <run>-{mixed,metrics-before,metrics-after,monitoring}-cloud.json.
// The report is of the first valid run; a run is invalid only for the technical
// reasons written down before the first one (results/raw/k6/*-targets-cloud.md).
// Text in <run>-notes-cloud.md, if any, is appended to the report.

import (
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

// Targets of blueprint §5 and results/PREDICTIONS.md P13.
const (
	targetP50Ms     = 5.0
	targetP99Ms     = 25.0
	targetSwapRatio = 1.5
	targetBulkMs    = 250.0
	targetErrorRate = 0.001 // R39
	targetPeakMiB   = 850.0 // R35
	instanceMiB     = 1024.0

	saturatedCPU = 0.90 // the k6 job's utilisation at which a run is invalid
	maxDropped   = 0.01 // share of planned iterations; above it the load was not delivered

	priceJobVCPUs     = 0.000018
	priceServiceVCPUs = 0.000024
	pricePerMillion   = 0.40

	routeLookup = "/v1/lookup"
	routeEnrich = "/v1/enrich"
	bucketS     = 5.0 // the width of generation_by_bucket (loadtest/traffic.js)
)

type k6Summary struct {
	Label          string `json:"label"`
	RegionMeasured string `json:"region_measured"`
	ServerURL      string `json:"server_url"`
	Start          string `json:"start"`
	End            string `json:"end"`
	Generations    []struct {
		TS     float64            `json:"t_s"`
		Counts map[string]float64 `json:"counts"`
	} `json:"generation_by_bucket"`
	ServerMetrics *metricsSnapshot `json:"server_metrics"`
	Metrics       map[string]struct {
		Values map[string]float64 `json:"values"`
	} `json:"metrics"`
}

// value is one value of a k6 metric, 0 when the metric never got a sample.
func (s *k6Summary) value(metric, key string) float64 { return s.Metrics[metric].Values[key] }

func (s *k6Summary) count(metric string) float64 { return s.value(metric, "count") }

type latencyReport struct {
	Count uint64  `json:"count"`
	P50Ms float64 `json:"p50_ms"`
	P95Ms float64 `json:"p95_ms"`
	P99Ms float64 `json:"p99_ms"`
}

type routeSnapshot struct {
	latencyReport
	Errors4xx uint64                   `json:"errors_4xx"`
	Errors5xx uint64                   `json:"errors_5xx"`
	Windows   map[string]latencyReport `json:"windows"`
}

type metricsSnapshot struct {
	ReadAt  string                   `json:"read_at"`
	Routes  map[string]routeSnapshot `json:"routes"`
	Runtime struct {
		HeapBytes uint64 `json:"heap_bytes"`
	} `json:"runtime"`
	Generation uint64 `json:"generation"`
	Swaps      uint64 `json:"swaps"`
}

type timeSeries struct {
	Metric struct {
		Labels map[string]string `json:"labels"`
	} `json:"metric"`
	Resource struct {
		Labels map[string]string `json:"labels"`
	} `json:"resource"`
	Points []struct {
		Interval struct {
			EndTime string `json:"endTime"`
		} `json:"interval"`
		Value struct {
			Int64  string   `json:"int64Value"`
			Double *float64 `json:"doubleValue"`
			Dist   *struct {
				BucketOptions struct {
					Linear *struct {
						N      int     `json:"numFiniteBuckets"`
						Width  float64 `json:"width"`
						Offset float64 `json:"offset"`
					} `json:"linearBuckets"`
				} `json:"bucketOptions"`
				BucketCounts []string `json:"bucketCounts"`
			} `json:"distributionValue"`
		} `json:"value"`
	} `json:"points"`
}

type monitoringFile struct {
	Window struct {
		Start string `json:"start"`
		End   string `json:"end"`
	} `json:"window"`
	JobOK     bool `json:"job_ok"`
	Execution struct {
		Name        string `json:"name"`
		StartedAt   string `json:"started_at"`
		CompletedAt string `json:"completed_at"`
		CPU         string `json:"cpu"`
		Memory      string `json:"memory"`
	} `json:"execution"`
	Service struct {
		Instances []timeSeries `json:"instance_count"`
		Memory    []timeSeries `json:"memory_utilizations"`
		Billable  []timeSeries `json:"billable_instance_time"`
		Requests  []timeSeries `json:"request_count"`
	} `json:"service"`
	Job struct {
		CPU    []timeSeries `json:"cpu_utilizations"`
		Memory []timeSeries `json:"memory_utilizations"`
	} `json:"job"`
}

// distMax is the upper bound of the highest bucket with a sample in any point
// of series, and the number of samples. Only linear buckets are read.
func distMax(series []timeSeries) (upper float64, samples int, err error) {
	for _, s := range series {
		for _, p := range s.Points {
			d := p.Value.Dist
			if d == nil {
				continue
			}
			for i, raw := range d.BucketCounts {
				n, err := strconv.Atoi(raw)
				if err != nil {
					return 0, 0, fmt.Errorf("bucket count %q: %w", raw, err)
				}
				if n == 0 {
					continue
				}
				l := d.BucketOptions.Linear
				if l == nil {
					return 0, 0, errors.New("distribution without linear buckets")
				}
				// Bucket 0 is below offset; bucket i ends at offset + i*width; the
				// last one has no upper bound, so its lower bound stands.
				upper = max(upper, l.Offset+l.Width*float64(min(i, l.N)))
				samples += n
			}
		}
	}
	return upper, samples, nil
}

// instanceMax is the largest number of instances at any sample time, idle and
// active and every revision together.
func instanceMax(series []timeSeries) (int, error) {
	at := map[string]int{}
	for _, s := range series {
		for _, p := range s.Points {
			n, err := strconv.Atoi(p.Value.Int64)
			if err != nil {
				return 0, fmt.Errorf("instance count %q: %w", p.Value.Int64, err)
			}
			at[p.Interval.EndTime] += n
		}
	}
	most := 0
	for _, n := range at {
		most = max(most, n)
	}
	return most, nil
}

func sumDouble(series []timeSeries) float64 {
	var total float64
	for _, s := range series {
		for _, p := range s.Points {
			if p.Value.Double != nil {
				total += *p.Value.Double
			}
		}
	}
	return total
}

type loadRun struct {
	name       string
	summary    *k6Summary // nil if the job uploaded none
	before     metricsSnapshot
	after      metricsSnapshot
	monitoring monitoringFile
	notes      string

	jobCPU       float64
	jobCPUSample int
	invalid      []string
}

func readJSONFile(path string, v any) error {
	raw, err := os.ReadFile(path) //nolint:gosec // an evidence file the operator names
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func readLoadRun(dir, name string) (*loadRun, error) {
	r := &loadRun{name: name}
	file := func(kind string) string { return filepath.Join(dir, name+"-"+kind+"-cloud.json") }
	if err := readJSONFile(file("metrics-before"), &r.before); err != nil {
		return nil, err
	}
	if err := readJSONFile(file("metrics-after"), &r.after); err != nil {
		return nil, err
	}
	if err := readJSONFile(file("monitoring"), &r.monitoring); err != nil {
		return nil, err
	}
	var sum k6Summary
	switch err := readJSONFile(file("mixed"), &sum); {
	case err == nil:
		r.summary = &sum
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	notes, err := os.ReadFile(filepath.Join(dir, name+"-notes-cloud.md")) //nolint:gosec // the operator's notes
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read notes: %w", err)
	}
	r.notes = strings.TrimSpace(string(notes))
	if r.jobCPU, r.jobCPUSample, err = distMax(r.monitoring.Job.CPU); err != nil {
		return nil, fmt.Errorf("%s: job CPU: %w", name, err)
	}
	r.invalid = r.invalidity()
	return r, nil
}

// invalidity is why a run is invalid, empty for a valid one. These are the
// rules written before the first run; a missed target is not among them.
func (r *loadRun) invalidity() []string {
	var why []string
	if !r.monitoring.JobOK {
		why = append(why, "the job execution failed")
	}
	if r.summary == nil {
		return append(why, "the job's summary was lost")
	}
	if r.summary.count("swap_ok") == 0 {
		why = append(why, "no forced swap succeeded")
	}
	switch {
	case r.jobCPUSample == 0:
		why = append(why, "Cloud Monitoring holds no CPU sample of the k6 job, so saturation cannot be ruled out")
	case r.jobCPU >= saturatedCPU:
		why = append(why, fmt.Sprintf("the client was saturated (k6 job CPU reached %.0f%%)", 100*r.jobCPU))
	}
	if gens := r.generations(); len(gens) > 1 || r.before.Generation != r.after.Generation {
		why = append(why, "a new generation was published during the run")
	}
	return why
}

// generations lists the generations that answered, in order.
func (r *loadRun) generations() []string {
	seen := map[string]bool{}
	for _, b := range r.summary.Generations {
		for g := range b.Counts {
			if g != "none" {
				seen[g] = true
			}
		}
	}
	var out []string
	for g := range seen {
		out = append(out, g)
	}
	slices.Sort(out)
	return out
}

// skewSeconds is the length of the 5 s buckets in which two or more
// generations answered.
func (r *loadRun) skewSeconds() float64 {
	var s float64
	for _, b := range r.summary.Generations {
		n := 0
		for g := range b.Counts {
			if g != "none" {
				n++
			}
		}
		if n > 1 {
			s += bucketS
		}
	}
	return s
}

// runNames lists the runs in dir, oldest first: <date>, <date>.2, ...
func runNames(dir string) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*-metrics-before-cloud.json"))
	if err != nil {
		return nil, fmt.Errorf("list runs: %w", err)
	}
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = strings.TrimSuffix(filepath.Base(f), "-metrics-before-cloud.json")
	}
	key := func(name string) (string, int) {
		date, n, _ := strings.Cut(name, ".")
		i, _ := strconv.Atoi(n) // "" is the first run of its day
		return date, i
	}
	slices.SortFunc(names, func(a, b string) int {
		da, na := key(a)
		db, nb := key(b)
		if c := strings.Compare(da, db); c != 0 {
			return c
		}
		return na - nb
	})
	return names, nil
}

func runLoadReport(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("loadreport", flag.ContinueOnError)
	dir := fs.String("dir", "results/raw/k6", "directory of the load-test runs")
	out := fs.String("out", "results/load.md", "report to write")
	cold := fs.String("coldstart", "results/raw/coldstart", "directory of the cold-start series (for P13)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	names, err := runNames(*dir)
	if err != nil {
		return fmt.Errorf("loadreport: %w", err)
	}
	if len(names) == 0 {
		return fmt.Errorf("loadreport: no run in %s", *dir)
	}
	var runs []*loadRun
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("loadreport: %w", err)
		}
		r, err := readLoadRun(*dir, name)
		if err != nil {
			return fmt.Errorf("loadreport: %w", err)
		}
		runs = append(runs, r)
	}
	chosen := runs[len(runs)-1]
	if i := slices.IndexFunc(runs, func(r *loadRun) bool { return len(r.invalid) == 0 }); i >= 0 {
		chosen = runs[i]
	}
	if chosen.summary == nil {
		return fmt.Errorf("loadreport: no run has a summary (%s: %s)", chosen.name, strings.Join(chosen.invalid, "; "))
	}
	series, err := readColdSeries(ctx, *cold)
	if err != nil {
		return fmt.Errorf("loadreport: %w", err)
	}
	report, err := loadMarkdown(chosen, runs, series, filepath.ToSlash(*dir))
	if err != nil {
		return fmt.Errorf("loadreport: %s: %w", chosen.name, err)
	}
	if err := os.WriteFile(*out, report, 0o644); err != nil { //nolint:gosec // a public report
		return fmt.Errorf("loadreport: %w", err)
	}
	if _, err := fmt.Fprintf(stdout, "wrote %s from run %s (%d run(s) in %s)\n", *out, chosen.name, len(runs), *dir); err != nil {
		return fmt.Errorf("loadreport: %w", err)
	}
	return nil
}

// Who took a /metrics snapshot.
const (
	operatorScrape = "the operator's scrape after the run (curl from a laptop)"
	jobScrape      = "the k6 job's own scrape at the end of the run (us-central1)"
)

func queriesOf(s *metricsSnapshot) uint64 {
	return s.Routes[routeLookup].Count + s.Routes[routeEnrich].Count
}

// snapshots are the two /metrics snapshots taken after the load. With two
// instances each may come from either, so the server figures are those of the
// one that counted the most queries; other is the second one, nil without it.
func (r *loadRun) snapshots() (used *metricsSnapshot, usedBy string, other *metricsSnapshot, otherBy string) {
	used, usedBy = &r.after, operatorScrape
	if r.summary != nil && r.summary.ServerMetrics != nil {
		other, otherBy = r.summary.ServerMetrics, jobScrape
		if queriesOf(other) > queriesOf(used) {
			used, usedBy, other, otherBy = other, otherBy, used, usedBy
		}
	}
	return used, usedBy, other, otherBy
}

// loadFigures are the numbers the report's verdicts rest on.
type loadFigures struct {
	lookup, enrich                        routeSnapshot
	steady, swap                          latencyReport // of the point lookups
	ratio, bulkRatio                      float64
	ok, limited, other4xx, errors5xx, non float64
	errorRate                             float64
	heapMiB, memUtil, memMiB, peakMiB     float64
	memSamples, instances                 int
	droppedShare                          float64
}

func figures(r *loadRun) (loadFigures, error) {
	var f loadFigures
	var ok bool
	snap, _, _, _ := r.snapshots()
	if f.lookup, ok = snap.Routes[routeLookup]; !ok {
		return f, errors.New("/metrics after the run has no " + routeLookup)
	}
	if f.enrich, ok = snap.Routes[routeEnrich]; !ok {
		return f, errors.New("/metrics after the run has no " + routeEnrich)
	}
	f.steady, f.swap = f.lookup.Windows["steady"], f.lookup.Windows["swap"]
	if f.steady.Count == 0 || f.swap.Count == 0 {
		return f, errors.New("no point lookup in the steady or the swap window")
	}
	f.ratio = f.swap.P99Ms / f.steady.P99Ms
	f.bulkRatio = f.enrich.Windows["swap"].P99Ms / f.enrich.Windows["steady"].P99Ms

	s := r.summary
	f.ok, f.limited = s.count("status_2xx"), s.count("status_429")
	f.other4xx, f.errors5xx, f.non = s.count("status_4xx_other"), s.count("status_5xx"), s.count("status_0")
	all := f.ok + f.limited + f.other4xx + f.errors5xx + f.non
	if all == 0 {
		return f, errors.New("the summary counts no response")
	}
	f.errorRate = (all - f.ok) / all

	f.heapMiB = s.value("server_heap_bytes", "max") / (1 << 20)
	var err error
	if f.memUtil, f.memSamples, err = distMax(r.monitoring.Service.Memory); err != nil {
		return f, fmt.Errorf("service memory: %w", err)
	}
	if f.memSamples == 0 || f.heapMiB == 0 {
		return f, errors.New("no memory sample, from Monitoring or from the scraper")
	}
	f.memMiB = f.memUtil * instanceMiB
	f.peakMiB = max(f.memMiB, f.heapMiB)
	if f.instances, err = instanceMax(r.monitoring.Service.Instances); err != nil {
		return f, err
	}
	dropped := s.count("dropped_iterations")
	if planned := s.count("iterations") + dropped; planned > 0 {
		f.droppedShare = dropped / planned
	}
	return f, nil
}

func ms(x float64) string { return num(x, 2) }

func loadMarkdown(r *loadRun, runs []*loadRun, cold *coldSeries, dir string) ([]byte, error) {
	f, err := figures(r)
	if err != nil {
		return nil, err
	}
	s, m := r.summary, &r.monitoring
	var b bytes.Buffer
	w := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }

	valid := len(r.invalid) == 0
	delivered := f.droppedShare <= maxDropped
	// score is the verdict of one target: nothing is scored on an invalid run.
	score := func(ok bool) string {
		if !valid {
			return "not scored (invalid run)"
		}
		return pick(ok, "**HIT**", "**MISS**")
	}
	latencyScore := func(ok bool) string { return score(ok && delivered) }

	w("# Load test (R32, R33, R35, R39, R54, R73)\n\n")
	w("`%s`. Server: Cloud Run service `rewind` (1 vCPU, 1 GiB, max 2 instances, concurrency 80,\n`GOMEMLIMIT` 850 MiB). Client: Cloud Run job `k6-load` (%s vCPU, %s, k6 2.4.0, `loadtest/mixed.js`), region measured\n`%s`. Run `%s`, execution `%s`, %s to %s. Raw files: `%s/%s-*-cloud.json`.\n",
		s.Label, m.Execution.CPU, m.Execution.Memory, s.RegionMeasured, r.name, m.Execution.Name, s.Start, s.End, dir, r.name)
	w("Targets and validity rules were committed before the run: `%s/*-targets-cloud.md`. This file is written by\n`go run ./cmd/rrtool loadreport`.\n\n", dir)
	w("Load: 60 s at 10 req/s, then point lookups ramping 10 to 200 req/s over 5 min and holding 2 min, beside 5 bulk requests\nof 10,000 pairs a second, with a forced swap every 60 s.\n\n")
	if !valid {
		w("**This run is INVALID: %s.**\n\n", strings.Join(r.invalid, "; "))
	} else {
		w("**The run is valid**: the job succeeded, the client was not saturated, swaps succeeded and no generation was published.\n\n")
	}

	coldTTFB := spreadOf(cold.runs, func(c coldRun) float64 { return c.ttfb })
	w("## Predictions vs results (P13)\n\n")
	w("All `cloud`, server and client in us-central1.\n\n")
	w("| P13 prediction | Measured | Verdict |\n| --- | --- | --- |\n")
	w("| Cold start p99 ≤ 6 s | %s s over %d cold starts (`results/coldstart.md`) | %s |\n",
		num(coldTTFB.p99, 2), len(cold.runs), pick(coldTTFB.p99 <= coldTargetS, "**HIT**", "**MISS**"))
	w("| Warm p99 ≤ 25 ms | %s ms, point lookups, server, steady window | %s |\n", ms(f.steady.P99Ms), latencyScore(f.steady.P99Ms <= targetP99Ms))
	w("| Swap-window p99 ≤ 1.5 × steady | %s ms / %s ms = %s × | %s |\n",
		ms(f.swap.P99Ms), ms(f.steady.P99Ms), num(f.ratio, 2), latencyScore(f.ratio <= targetSwapRatio))
	w("| 429s = 0 in the ramp | %.0f (whole run) | %s |\n", f.limited, score(f.limited == 0))
	w("| Peak swap memory ≤ 850 MiB | %s MiB | %s |\n\n", num(f.peakMiB, 0), score(f.peakMiB <= targetPeakMiB))

	w("## Targets written before the run\n\n")
	w("| # | Target | Measured | Verdict |\n| --- | --- | --- | --- |\n")
	w("| T1 | Server p50 ≤ 5 ms and p99 ≤ 25 ms (R32) | p50 %s ms, p99 %s ms | %s |\n",
		ms(f.steady.P50Ms), ms(f.steady.P99Ms), latencyScore(f.steady.P50Ms <= targetP50Ms && f.steady.P99Ms <= targetP99Ms))
	w("| T2 | Swap-window p99 ≤ 1.5 × steady (R32) | %s × | %s |\n", num(f.ratio, 2), latencyScore(f.ratio <= targetSwapRatio))
	w("| T3 | Bulk server p99 ≤ 250 ms (R33) | %s ms | %s |\n", ms(f.enrich.P99Ms), latencyScore(f.enrich.P99Ms <= targetBulkMs))
	w("| T4 | 429 count = 0 | %.0f | %s |\n", f.limited, score(f.limited == 0))
	w("| T5 | Error rate ≤ 0.1%% (R39) | %s%% | %s |\n", num(100*f.errorRate, 3), score(f.errorRate <= targetErrorRate))
	w("| T6 | Peak memory ≤ 850 MiB (R35) | %s MiB | %s |\n\n", num(f.peakMiB, 0), score(f.peakMiB <= targetPeakMiB))

	w("## Client latency\n\n")
	w("`cloud`: timed by k6 in the job (us-central1) against the service (us-central1). Excludes DNS, connect and TLS set-up.\n\n")
	w("| Traffic | Requests | p50 (ms) | p95 (ms) | p99 (ms) | max (ms) |\n| --- | --- | --- | --- | --- | --- |\n")
	for _, row := range []struct{ name, scenario string }{
		{"Point lookups, ramp and hold", "point"}, {"Bulk 10,000 pairs", "bulk"}, {"Point lookups, 60 s warm-up", "warmup"},
	} {
		name := "http_req_duration{scenario:" + row.scenario + "}"
		if s.count(name) == 0 {
			return nil, fmt.Errorf("the summary has no %s", name)
		}
		w("| %s | %.0f | %s | %s | %s | %s |\n", row.name, s.count(name),
			ms(s.value(name, "med")), ms(s.value(name, "p(95)")), ms(s.value(name, "p(99)")), ms(s.value(name, "max")))
	}

	w("\n## Server latency, steady and swap windows\n\n")
	_, usedBy, other, otherBy := r.snapshots()
	w("`cloud`: timed inside the service (us-central1), load from the k6 job; read from `/metrics`. A request is in the swap\nwindow when any part of it is within 5 s of a swap. Log-bucket histograms: a percentile is off by at most one bucket\n(about 19%%). Requests that ended in the last 5 s before the scrape are in \"all\" only.\n\nSource: %s, the one of the two after-load snapshots that counted the most queries.\n\n", usedBy)
	w("| Route | Window | Requests | p50 (ms) | p95 (ms) | p99 (ms) |\n| --- | --- | --- | --- | --- | --- |\n")
	for _, row := range []struct {
		name  string
		route routeSnapshot
	}{{routeLookup, f.lookup}, {routeEnrich, f.enrich}} {
		for _, win := range []struct {
			name string
			l    latencyReport
		}{{"steady", row.route.Windows["steady"]}, {"swap", row.route.Windows["swap"]}, {"all", row.route.latencyReport}} {
			w("| `%s` | %s | %d | %s | %s | %s |\n", row.name, win.name, win.l.Count, ms(win.l.P50Ms), ms(win.l.P95Ms), ms(win.l.P99Ms))
		}
	}
	w("\nSwap p99 / steady p99: **%s ×** for point lookups, %s × for bulk.\n\n", num(f.ratio, 2), num(f.bulkRatio, 2))

	sentLookups := s.count("http_req_duration{scenario:point}") + s.count("http_req_duration{scenario:warmup}")
	sentBulk := s.count("http_req_duration{scenario:bulk}")
	earlier := r.before.Routes[routeLookup].Count + r.before.Routes[routeEnrich].Count
	counted := float64(f.lookup.Count + f.enrich.Count)
	covered := (counted - float64(earlier)) / (sentLookups + sentBulk)
	w("Coverage: this instance counts %d lookups and %d bulk requests; k6 sent %.0f and %.0f. Before the run the service\nhad counted %d of these two routes. ", f.lookup.Count, f.enrich.Count, sentLookups, sentBulk, earlier)
	switch {
	case f.instances > 1 || covered < 0.99 || covered > 1.01:
		w("Up to %d instances ran and `/metrics` answers from one, so these server figures\nare **partial**: they hold %s%% of the requests.\n\n", f.instances, num(100*covered, 2))
	default:
		w("So these figures cover the whole run.\n\n")
	}
	if other != nil && queriesOf(other) != uint64(counted) {
		o, e := other.Routes[routeLookup], other.Routes[routeEnrich]
		w("The other snapshot, %s, counted %d lookups (p99 %s ms) and %d bulk\nrequests (p99 %s ms).", otherBy, o.Count, ms(o.P99Ms), e.Count, ms(e.P99Ms))
		if float64(queriesOf(other))+counted == sentLookups+sentBulk {
			w(" The two snapshots add up to exactly the requests sent, so they are the two instances.")
		}
		w("\n\n")
	}

	w("## Responses\n\n")
	w("`cloud`: counted by k6 (us-central1) for every query to the service (us-central1).\n\n")
	w("| 2xx | 429 | other 4xx | 5xx | no response | error rate |\n| --- | --- | --- | --- | --- | --- |\n")
	w("| %.0f | %.0f | %.0f | %.0f | %.0f | %s%% |\n\n", f.ok, f.limited, f.other4xx, f.errors5xx, f.non, num(100*f.errorRate, 3))
	w("Predicted 429s: 0. Measured: %.0f. 5xx measured: %.0f. The server has no rate limiter of its own; a 429 would come from\nCloud Run's caps (2 instances of 80), which were not changed.\n", f.limited, f.errors5xx)
	w("Cloud Run's own request count over the window, all callers (`request_count`): %s.\n\n", requestCounts(m.Service.Requests))

	w("## Swaps and generation skew (R73)\n\n")
	w("`cloud`, seen by k6 from `X-Generation` on every query response.\n\n")
	w("- Forced swaps: %.0f succeeded, %.0f refused because one was running (409), %.0f failed. A swap took %s ms at the median,\n  %s ms at most, as the client saw it.\n",
		s.count("swap_ok"), s.count("swap_conflict"), s.count("swap_failed"), ms(s.value("swap_duration_ms", "med")), ms(s.value("swap_duration_ms", "max")))
	w("- Generations that answered: %s. Seconds in which two answered in the same 5-second bucket: **%.0f**.\n", strings.Join(r.generations(), ", "), r.skewSeconds())
	if len(r.generations()) == 1 {
		w("- Zero skew is expected by design here: a forced swap reloads the generation already held. It shows nothing about how\n  two replicas behave while a new generation is being published, which this run did not test.\n\n")
	} else {
		w("\n")
	}

	revisions := map[string]bool{}
	for _, series := range m.Service.Instances {
		revisions[series.Resource.Labels["revision_name"]] = true
	}
	w("## Memory and instances (R35)\n\n")
	w("`cloud`: the service in us-central1 under the load above.\n\n")
	w("| Measure | Value |\n| --- | --- |\n")
	w("| Max instances (Monitoring `instance_count`, idle and active, sampled each minute; %d revision(s)) | %d |\n", len(revisions), f.instances)
	w("| Peak Go heap, objects only, scraped from `/metrics` every 5 s | %s MiB |\n", num(f.heapMiB, 0))
	w("| Peak memory utilisation (Monitoring, upper bound of its 1%% bucket) × 1 GiB | %s%% = %s MiB |\n", num(100*f.memUtil, 0), num(f.memMiB, 0))
	w("| Limit (R35) | 850 MiB |\n\n")
	w("Peak used for T6: %s MiB, **%s MiB %s the limit**. ", num(f.peakMiB, 0), num(math.Abs(targetPeakMiB-f.peakMiB), 0), pick(f.peakMiB <= targetPeakMiB, "under", "over"))
	if f.instances > 1 {
		w("The heap figure is partial: it comes from whichever instance answered each scrape.\n")
	}
	w("Both are samples: a peak shorter than the sampling interval can be missed.\n\n")

	jobMem, _, err := distMax(m.Job.Memory)
	if err != nil {
		return nil, fmt.Errorf("job memory: %w", err)
	}
	w("## Was the client the bottleneck?\n\n")
	w("`cloud`: the k6 job in us-central1. CPU and memory are Monitoring's per-minute samples (upper bound of the bucket).\n\n")
	w("- CPU utilisation, max: **%s%%** (a run is invalid at %.0f%%).\n", num(100*r.jobCPU, 0), 100*saturatedCPU)
	w("- Memory utilisation, max: %s%%.\n", num(100*jobMem, 0))
	w("- `dropped_iterations`: **%.0f** (%s%% of the planned iterations; the limit for delivered load is %.0f%%).\n",
		s.count("dropped_iterations"), num(100*f.droppedShare, 2), 100*maxDropped)
	w("- %s\n\n", pick(r.jobCPUSample > 0 && r.jobCPU < saturatedCPU && delivered,
		"The client was not the limit and delivered the planned load.", "The planned load was not shown to be delivered by an unsaturated client."))

	if err := costSection(w, r, sentLookups+sentBulk); err != nil {
		return nil, err
	}

	if err := runsSection(w, r, runs); err != nil {
		return nil, err
	}
	if r.notes != "" {
		w("\n## Notes\n\n%s\n", r.notes)
	}
	return b.Bytes(), nil
}

// runsSection lists every run, valid or not, with its key figures beside each
// other, so that no run is out of sight.
func runsSection(w func(string, ...any), reported *loadRun, runs []*loadRun) error {
	w("## Runs\n\n")
	w("Every run that was made, all `cloud`, server and client in us-central1. Latencies are server p99 from `/metrics`.\n")
	w("An invalid run's figures are shown for the record and score nothing.\n\n")
	w("| Run | k6 vCPU | k6 CPU max | Valid | Point steady (ms) | Point swap (ms) | Bulk (ms) | 429 | 5xx | Peak MiB | Instances |\n")
	w("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	var why []string
	for _, r := range runs {
		state := pick(len(r.invalid) == 0, "yes", "**no**") + pick(r == reported, " (reported)", "")
		if len(r.invalid) > 0 {
			why = append(why, fmt.Sprintf("- `%s` is invalid: %s.", r.name, strings.Join(r.invalid, "; ")))
		}
		if r.summary == nil {
			w("| `%s` | %s | n/a | %s | n/a | n/a | n/a | n/a | n/a | n/a | n/a |\n", r.name, r.monitoring.Execution.CPU, state)
			continue
		}
		f, err := figures(r)
		if err != nil {
			return fmt.Errorf("run %s: %w", r.name, err)
		}
		w("| `%s` | %s | %s%% | %s | %s | %s | %s | %.0f | %.0f | %s | %d |\n", r.name, r.monitoring.Execution.CPU,
			num(100*r.jobCPU, 0), state, ms(f.steady.P99Ms), ms(f.swap.P99Ms), ms(f.enrich.P99Ms), f.limited, f.errors5xx,
			num(f.peakMiB, 0), f.instances)
	}
	w("\nThe first valid run is the one reported.\n")
	if len(why) > 0 {
		w("\n%s\n", strings.Join(why, "\n"))
	}
	return nil
}

// requestCounts is the platform's request count by response code.
func requestCounts(series []timeSeries) string {
	by := map[string]int{}
	for _, s := range series {
		for _, p := range s.Points {
			n, err := strconv.Atoi(p.Value.Int64)
			if err != nil {
				continue
			}
			by[s.Metric.Labels["response_code"]] += n
		}
	}
	if len(by) == 0 {
		return "no sample"
	}
	var codes []string
	for c := range by {
		codes = append(codes, c)
	}
	slices.Sort(codes)
	for i, c := range codes {
		codes[i] = fmt.Sprintf("%s: %s", c, commas(int64(by[c])))
	}
	return strings.Join(codes, ", ")
}

func costSection(w func(string, ...any), r *loadRun, queries float64) error {
	m := &r.monitoring
	start, err := time.Parse(time.RFC3339Nano, m.Execution.StartedAt)
	if err != nil {
		return fmt.Errorf("execution start: %w", err)
	}
	end, err := time.Parse(time.RFC3339Nano, m.Execution.CompletedAt)
	if err != nil {
		return fmt.Errorf("execution end: %w", err)
	}
	jobCPUs, err := strconv.ParseFloat(m.Execution.CPU, 64)
	if err != nil {
		return fmt.Errorf("job cpu %q: %w", m.Execution.CPU, err)
	}
	jobS := end.Sub(start).Seconds() * jobCPUs
	serviceS := sumDouble(m.Service.Billable) // 1 vCPU an instance
	requests := r.summary.count("http_reqs")
	jobCost, serviceCost, requestCost := jobS*priceJobVCPUs, serviceS*priceServiceVCPUs, requests/1e6*pricePerMillion

	w("## Run cost\n\n")
	w("List price, from this run's usage in us-central1:\n\n")
	w("| Item | Usage | Price | Cost |\n| --- | --- | --- | --- |\n")
	w("| Job `k6-load` vCPU | %s vCPU-s | $0.000018 | $%s |\n", num(jobS, 0), num(jobCost, 4))
	w("| Service vCPU (Monitoring `billable_instance_time` × 1 vCPU) | %s vCPU-s | $0.000024 | $%s |\n", num(serviceS, 0), num(serviceCost, 4))
	w("| Requests (k6 `http_reqs`; %s of them queries) | %s | $0.40 per million | $%s |\n", commas(int64(queries)), commas(int64(requests)), num(requestCost, 4))
	w("| **Total** |  |  | **$%s** |\n\n", num(jobCost+serviceCost+requestCost, 3))
	w("This falls inside the monthly free tier (180,000 vCPU-s and 2 million requests for services, 240,000 vCPU-s for jobs),\nso the expected charge is $0. Memory GiB-seconds, also inside the free tier, are not in this sum.\n\n")
	return nil
}
