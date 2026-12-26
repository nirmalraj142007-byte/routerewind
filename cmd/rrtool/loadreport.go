package main

// rrtool loadreport: results/load.md from the files scripts/loadtest.sh saved
// (blueprint §10; R32, R33, R35, R39, R54, R73).
//
//	rrtool loadreport [-dir results/raw/k6] [-out results/load.md] [-coldstart results/raw/coldstart]
//
// A run is the four files <run>-{mixed,metrics-before,metrics-after,monitoring}-cloud.json
// and, for the "Cloud Run" latency columns, <run>-requestlog-cloud.csv.gz with
// <run>-instances-cloud.jsonl (scripts/requestlog.sh).
//
// Every latency is shown three ways: as the client (k6) saw it, as Cloud Run's
// request log has it, and as the server's own timer has it, which is handler
// time only.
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
	log        *requestLog // nil without the request log
	swapLoads  []float64   // load_ms of the swaps during the run, sorted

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
	if err := r.readLogs(filepath.Join(dir, name)); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return r, nil
}

// readLogs adds the request log of the run, if it was saved.
func (r *loadRun) readLogs(prefix string) error {
	if r.summary == nil {
		return nil
	}
	requests, err := readRequestCSV(prefix + "-requestlog-cloud.csv.gz")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	swaps, err := readSwaps(prefix + "-instances-cloud.jsonl")
	if err != nil {
		return err
	}
	from, err1 := time.Parse(time.RFC3339Nano, r.summary.Start)
	to, err2 := time.Parse(time.RFC3339Nano, r.summary.End)
	if err := errors.Join(err1, err2); err != nil {
		return fmt.Errorf("run window: %w", err)
	}
	lo, hi := unixSeconds(from), unixSeconds(to)
	var at []float64
	for _, s := range swaps {
		at = append(at, s.at)
		if s.at >= lo && s.at <= hi {
			r.swapLoads = append(r.swapLoads, s.loadMs)
		}
	}
	slices.Sort(r.swapLoads)
	r.log = summariseLog(requests, at, lo, hi)
	return nil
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

const notCollected = "not collected"

// logged formats a request-log figure, or says that there is none.
func (r *loadRun) logged(pick func(*requestLog) float64) string {
	if r.log == nil {
		return notCollected
	}
	return ms(pick(r.log))
}

// latencyChecks are the latency targets on one measure.
type latencyChecks struct{ p50p99, swap, bulk bool }

func checksOf(steadyP50, steadyP99, swapP99, bulkP99 float64) latencyChecks {
	return latencyChecks{
		p50p99: steadyP50 <= targetP50Ms && steadyP99 <= targetP99Ms,
		swap:   swapP99/steadyP99 <= targetSwapRatio,
		bulk:   bulkP99 <= targetBulkMs,
	}
}

// onBoth is a verdict over handler time and, if the request log was saved, over
// Cloud Run request latency.
func onBoth(handler bool, platform *bool) string {
	switch {
	case platform == nil:
		return pick(handler, "**HIT**", "**MISS**") + " on handler time"
	case handler == *platform:
		return pick(handler, "**HIT**", "**MISS**")
	case handler:
		return "**HIT** on handler time, **MISS** on Cloud Run request latency"
	default:
		return "**MISS** on handler time, HIT on Cloud Run request latency"
	}
}

// requirement is the same for a requirement of the blueprint.
func requirement(handler bool, platform *bool) string {
	switch {
	case platform == nil:
		return pick(handler, "met", "MISSED") + " on handler time; Cloud Run request latency not collected"
	case handler && *platform:
		return "met"
	case handler:
		return "met on handler time, missed on Cloud Run request latency"
	case *platform:
		return "missed on handler time, met on Cloud Run request latency"
	default:
		return "MISSED"
	}
}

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
	const unscored = "not scored (invalid run)"
	handler := checksOf(f.steady.P50Ms, f.steady.P99Ms, f.swap.P99Ms, f.enrich.P99Ms)
	var platform *latencyChecks
	if l := r.log; l != nil {
		c := checksOf(l.lookup.steady.p50, l.lookup.steady.p99, l.lookup.swap.p99, l.enrich.all.p99)
		platform = &c
	}
	// latencyScore judges one check on both measures.
	latencyScore := func(check func(latencyChecks) bool) string {
		if !valid {
			return unscored
		}
		if platform == nil {
			return onBoth(check(handler) && delivered, nil)
		}
		p := check(*platform) && delivered
		return onBoth(check(handler) && delivered, &p)
	}
	scenario := func(name, key string) string {
		return ms(s.value("http_req_duration{scenario:"+name+"}", key))
	}
	for _, name := range []string{"point", "bulk", "warmup"} {
		if s.count("http_req_duration{scenario:"+name+"}") == 0 {
			return nil, fmt.Errorf("the summary has no http_req_duration{scenario:%s}", name)
		}
	}
	logRatio := func(w func(*requestLog) logWindows) string {
		if r.log == nil {
			return notCollected
		}
		return num(w(r.log).swap.p99/w(r.log).steady.p99, 2) + " ×"
	}
	lookups := func(l *requestLog) logWindows { return l.lookup }
	enriches := func(l *requestLog) logWindows { return l.enrich }

	w("# Load test (R32, R33, R35, R39, R54, R73)\n\n")
	w("`%s`. Server: Cloud Run service `rewind` (1 vCPU, 1 GiB, max 2 instances, concurrency 80,\n`GOMEMLIMIT` 850 MiB). Client: Cloud Run job `k6-load` (%s vCPU, %s, k6 2.4.0, `loadtest/mixed.js`), region measured\n`%s`. Run `%s`, execution `%s`, %s to %s. Raw files: `%s/%s-*-cloud.*`.\n",
		s.Label, m.Execution.CPU, m.Execution.Memory, s.RegionMeasured, r.name, m.Execution.Name, s.Start, s.End, dir, r.name)
	w("Targets and validity rules were committed before the run: `%s/*-targets-cloud.md`. This file is written by\n`go run ./cmd/rrtool loadreport`.\n\n", dir)
	w("Load: 60 s at 10 req/s, then point lookups ramping 10 to 200 req/s over 5 min and holding 2 min, beside 5 bulk requests\nof 10,000 pairs a second, with a forced swap every 60 s.\n\n")
	w("**Reloads were forced every 60 s in this test. In production a server reloads only when the ingest publishes, every\n6 hours.**\n\n")
	if !valid {
		w("**This run is INVALID: %s.**\n\n", strings.Join(r.invalid, "; "))
	} else {
		w("**The run is valid**: the job succeeded, the client was not saturated, swaps succeeded and no generation was published.\n\n")
	}

	w("## How latency is timed\n\n")
	w("Every latency below is `cloud` (server and client in us-central1) and is named for where it was timed:\n\n")
	w("- **Client**: k6 in the job. Excludes DNS, connect and TLS set-up.\n")
	w("- **Cloud Run**: the `latency` of the platform's request log (`%s-requestlog-cloud.csv.gz`), exact percentiles.\n", r.name)
	w("- **Handler time only**: the server's own timer, read from `/metrics`, from the handler's start to its return. It\n  leaves out any wait before the handler and the delivery of the response after it. Log-bucket histograms: a\n  percentile is off by at most one bucket (about 19%%).\n\n")

	w("## Requirements\n\n")
	if !valid {
		w("Not scored: the run is invalid.\n\n")
	} else {
		both := func(c latencyChecks) bool { return c.p50p99 && c.swap && delivered }
		bulk := func(c latencyChecks) bool { return c.bulk && delivered }
		var p32, p33 *bool
		if platform != nil {
			a, b := both(*platform), bulk(*platform)
			p32, p33 = &a, &b
		}
		w("- **R32** (warm and swap-window latency of point lookups): **%s**.\n", requirement(both(handler), p32))
		w("- **R33** (bulk p99 ≤ 250 ms): **%s**.\n\n", requirement(bulk(handler), p33))
	}

	coldTTFB := spreadOf(cold.runs, func(c coldRun) float64 { return c.ttfb })
	w("## Predictions vs results (P13)\n\n")
	w("| P13 prediction | Client (k6) | Cloud Run | Handler time only | Verdict |\n| --- | --- | --- | --- | --- |\n")
	w("| Cold start p99 ≤ 6 s, %d cold starts (`results/coldstart.md`) | %s s to first byte | %s | not timed by the handler | %s |\n",
		len(cold.runs), num(coldTTFB.p99, 2), notCollected, pick(coldTTFB.p99 <= coldTargetS, "**HIT**", "**MISS**"))
	w("| Warm p99 ≤ 25 ms, point lookups | %s ms (ramp and hold, reloads included) | %s ms, steady | %s ms, steady | %s |\n",
		scenario("point", "p(99)"), r.logged(func(l *requestLog) float64 { return l.lookup.steady.p99 }), ms(f.steady.P99Ms),
		latencyScore(func(c latencyChecks) bool { return c.p50p99 }))
	w("| Swap-window p99 ≤ 1.5 × steady | not recorded by window | %s | %s × | %s |\n",
		logRatio(lookups), num(f.ratio, 2), latencyScore(func(c latencyChecks) bool { return c.swap }))
	w("\n| P13 prediction | Measured | Verdict |\n| --- | --- | --- |\n")
	w("| 429s = 0 in the ramp | %.0f (whole run) | %s |\n", f.limited, score(f.limited == 0))
	w("| Peak swap memory ≤ 850 MiB | %s MiB | %s |\n\n", num(f.peakMiB, 0), score(f.peakMiB <= targetPeakMiB))

	w("## Targets written before the run\n\n")
	w("The targets file names the server timer, which is handler time only, for T1 to T3. Cloud Run's column was added after\nthe run.\n\n")
	w("| # | Target | Client (k6) | Cloud Run | Handler time only | Verdict |\n| --- | --- | --- | --- | --- | --- |\n")
	w("| T1 | p50 ≤ 5 ms and p99 ≤ 25 ms, point lookups, steady (R32) | p50 %s, p99 %s ms (all windows) | p50 %s, p99 %s ms | p50 %s, p99 %s ms | %s |\n",
		scenario("point", "med"), scenario("point", "p(99)"),
		r.logged(func(l *requestLog) float64 { return l.lookup.steady.p50 }), r.logged(func(l *requestLog) float64 { return l.lookup.steady.p99 }),
		ms(f.steady.P50Ms), ms(f.steady.P99Ms), latencyScore(func(c latencyChecks) bool { return c.p50p99 }))
	w("| T2 | Swap-window p99 ≤ 1.5 × steady (R32) | not recorded by window | %s | %s × | %s |\n",
		logRatio(lookups), num(f.ratio, 2), latencyScore(func(c latencyChecks) bool { return c.swap }))
	w("| T3 | Bulk p99 ≤ 250 ms (R33) | %s ms | %s ms | %s ms | %s |\n",
		scenario("bulk", "p(99)"), r.logged(func(l *requestLog) float64 { return l.enrich.all.p99 }), ms(f.enrich.P99Ms),
		latencyScore(func(c latencyChecks) bool { return c.bulk }))
	w("\n| # | Target | Measured | Verdict |\n| --- | --- | --- | --- |\n")
	w("| T4 | 429 count = 0 | %.0f | %s |\n", f.limited, score(f.limited == 0))
	w("| T5 | Error rate ≤ 0.1%% (R39) | %s%% | %s |\n", num(100*f.errorRate, 3), score(f.errorRate <= targetErrorRate))
	w("| T6 | Peak memory ≤ 850 MiB (R35) | %s MiB | %s |\n\n", num(f.peakMiB, 0), score(f.peakMiB <= targetPeakMiB))

	w("## Latency by traffic\n\n")
	w("Cloud Run and handler rows are from the instance that served the run; for point lookups they include the warm-up.\n\n")
	w("| Traffic | Timed by | Requests | p50 (ms) | p95 (ms) | p99 (ms) | max (ms) |\n| --- | --- | --- | --- | --- | --- | --- |\n")
	client := func(label, name string) {
		w("| %s | Client (k6) | %.0f | %s | %s | %s | %s |\n", label, s.count("http_req_duration{scenario:"+name+"}"),
			scenario(name, "med"), scenario(name, "p(95)"), scenario(name, "p(99)"), scenario(name, "max"))
	}
	server := func(label string, win func(*requestLog) logWindows, h latencyReport) {
		if r.log != nil {
			l := win(r.log).all
			w("| %s | Cloud Run | %d | %s | %s | %s | %s |\n", label, l.n, ms(l.p50), ms(l.p95), ms(l.p99), ms(l.max))
		}
		w("| %s | Handler time only | %d | %s | %s | %s | |\n", label, h.Count, ms(h.P50Ms), ms(h.P95Ms), ms(h.P99Ms))
	}
	client("Point lookups, ramp and hold", "point")
	server("Point lookups, all", lookups, f.lookup.latencyReport)
	client("Bulk 10,000 pairs", "bulk")
	server("Bulk 10,000 pairs", enriches, f.enrich.latencyReport)
	client("Point lookups, 60 s warm-up", "warmup")

	_, usedBy, other, otherBy := r.snapshots()
	w("\n## Steady and swap windows\n\n")
	w("A request is in the swap window when any part of it is within 5 s of a swap. The client keeps no per-request record,\nso it has no figure by window. Handler figures: %s, the one of the two after-load snapshots that counted the most\nqueries; requests that ended in the last 5 s before it are in \"all\" only.\n\n", usedBy)
	w("| Route | Window | Timed by | Requests | p50 (ms) | p95 (ms) | p99 (ms) |\n| --- | --- | --- | --- | --- | --- | --- |\n")
	for _, row := range []struct {
		name  string
		route routeSnapshot
		win   func(*requestLog) logWindows
	}{{routeLookup, f.lookup, lookups}, {routeEnrich, f.enrich, enriches}} {
		var l logWindows
		if r.log != nil {
			l = row.win(r.log)
		}
		for _, win := range []struct {
			name string
			h    latencyReport
			l    logStats
		}{{"steady", row.route.Windows["steady"], l.steady}, {"swap", row.route.Windows["swap"], l.swap}, {"all", row.route.latencyReport, l.all}} {
			if r.log != nil {
				w("| `%s` | %s | Cloud Run | %d | %s | %s | %s |\n", row.name, win.name, win.l.n, ms(win.l.p50), ms(win.l.p95), ms(win.l.p99))
			}
			w("| `%s` | %s | Handler time only | %d | %s | %s | %s |\n", row.name, win.name, win.h.Count, ms(win.h.P50Ms), ms(win.h.P95Ms), ms(win.h.P99Ms))
		}
	}
	w("\n| Swap p99 / steady p99 | Client (k6) | Cloud Run | Handler time only |\n| --- | --- | --- | --- |\n")
	w("| Point lookups | not recorded | %s | %s × |\n", logRatio(lookups), num(f.ratio, 2))
	w("| Bulk | not recorded | %s | %s × |\n\n", logRatio(enriches), num(f.bulkRatio, 2))

	sentLookups := s.count("http_req_duration{scenario:point}") + s.count("http_req_duration{scenario:warmup}")
	sentBulk := s.count("http_req_duration{scenario:bulk}")
	earlier := r.before.Routes[routeLookup].Count + r.before.Routes[routeEnrich].Count
	counted := float64(f.lookup.Count + f.enrich.Count)
	covered := (counted - float64(earlier)) / (sentLookups + sentBulk)
	w("Coverage: this instance counts %d lookups and %d bulk requests; k6 sent %.0f and %.0f. Before the run the service\nhad counted %d of these two routes. ", f.lookup.Count, f.enrich.Count, sentLookups, sentBulk, earlier)
	switch {
	case f.instances > 1 || covered < 0.99 || covered > 1.01:
		w("Up to %d instances ran and `/metrics` answers from one, so the handler figures\nare **partial**: they hold %s%% of the requests.\n\n", f.instances, num(100*covered, 2))
	default:
		w("So these figures cover the whole run.\n\n")
	}
	if other != nil && queriesOf(other) != uint64(counted) {
		o, e := other.Routes[routeLookup], other.Routes[routeEnrich]
		w("The other snapshot, %s, counted %d lookups (handler p99 %s ms) and %d\nbulk (%s ms).", otherBy, o.Count, ms(o.P99Ms), e.Count, ms(e.P99Ms))
		if float64(queriesOf(other))+counted == sentLookups+sentBulk {
			w(" The two snapshots add up to exactly the requests sent, so they are the two instances.")
		}
		w("\n")
		if l := r.log; l != nil {
			w("Cloud Run's log for the instances other than the main one: %d lookups (p99 %s ms) and %d bulk (%s ms).\n",
				l.otherLookup.n, ms(l.otherLookup.p99), l.otherEnrich.n, ms(l.otherEnrich.p99))
		}
		w("\n")
	}

	w("## Responses\n\n")
	w("`cloud`: counted by k6 (us-central1) for every query to the service (us-central1).\n\n")
	w("| 2xx | 429 | other 4xx | 5xx | no response | error rate |\n| --- | --- | --- | --- | --- | --- |\n")
	w("| %.0f | %.0f | %.0f | %.0f | %.0f | %s%% |\n\n", f.ok, f.limited, f.other4xx, f.errors5xx, f.non, num(100*f.errorRate, 3))
	w("Predicted 429s: 0. Measured: %.0f. 5xx measured: %.0f. The server has no rate limiter of its own; a 429 would come from\nCloud Run's caps (2 instances of 80), which were not changed.\n", f.limited, f.errors5xx)
	w("Cloud Run's own request count over the window, all callers (`request_count`): %s.\n\n", requestCounts(m.Service.Requests))

	w("## Swaps and generation skew (R73)\n\n")
	w("`cloud`, seen by k6 from `X-Generation` on every query response.\n\n")
	w("- Forced swaps (every 60 s here, every 6 hours in production): %.0f succeeded, %.0f refused because one was running (409),\n  %.0f failed.\n",
		s.count("swap_ok"), s.count("swap_conflict"), s.count("swap_failed"))
	w("- One swap, client: %s ms at the median, %s ms at most.\n", ms(s.value("swap_duration_ms", "med")), ms(s.value("swap_duration_ms", "max")))
	if n := len(r.swapLoads); n > 0 {
		w("- The load itself, from the server's `swap` log lines: %s ms at the median, %s ms at most (%d swaps).\n",
			ms(statsOf(r.swapLoads).p50), ms(r.swapLoads[n-1]), n)
	}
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
	w("Every run that was made, all `cloud`, server and client in us-central1.\n")
	w("An invalid run's figures are shown for the record and score nothing.\n\n")
	w("| Run | k6 vCPU | k6 CPU max | Valid | 429 | 5xx | Peak MiB | Instances |\n")
	w("| --- | --- | --- | --- | --- | --- | --- | --- |\n")
	var why []string
	latency := new(strings.Builder)
	for _, r := range runs {
		state := pick(len(r.invalid) == 0, "yes", "**no**") + pick(r == reported, " (reported)", "")
		if len(r.invalid) > 0 {
			why = append(why, fmt.Sprintf("- `%s` is invalid: %s.", r.name, strings.Join(r.invalid, "; ")))
		}
		if r.summary == nil {
			w("| `%s` | %s | n/a | %s | n/a | n/a | n/a | n/a |\n", r.name, r.monitoring.Execution.CPU, state)
			continue
		}
		f, err := figures(r)
		if err != nil {
			return fmt.Errorf("run %s: %w", r.name, err)
		}
		w("| `%s` | %s | %s%% | %s | %.0f | %.0f | %s | %d |\n", r.name, r.monitoring.Execution.CPU,
			num(100*r.jobCPU, 0), state, f.limited, f.errors5xx, num(f.peakMiB, 0), f.instances)
		client := func(scenario string) string {
			return ms(r.summary.value("http_req_duration{scenario:"+scenario+"}", "p(99)"))
		}
		cloudRun := [3]string{
			r.logged(func(l *requestLog) float64 { return l.lookup.steady.p99 }),
			r.logged(func(l *requestLog) float64 { return l.lookup.swap.p99 }),
			r.logged(func(l *requestLog) float64 { return l.enrich.all.p99 }),
		}
		fmt.Fprintf(latency, "| `%s` | Client (k6) | %s (all windows) | | %s |\n", r.name, client("point"), client("bulk"))
		fmt.Fprintf(latency, "| `%s` | Cloud Run | %s | %s | %s |\n", r.name, cloudRun[0], cloudRun[1], cloudRun[2])
		fmt.Fprintf(latency, "| `%s` | Handler time only | %s | %s | %s |\n", r.name, ms(f.steady.P99Ms), ms(f.swap.P99Ms), ms(f.enrich.P99Ms))
	}
	w("\np99 in ms:\n\n| Run | Timed by | Point steady | Point swap | Bulk |\n| --- | --- | --- | --- | --- |\n%s", latency.String())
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
