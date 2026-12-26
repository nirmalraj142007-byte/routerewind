package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// loadFixture writes the four files of a run named name into dir. The k6 job's
// CPU reaches bucket cpuBucket (of 1%), and it counted limited 429s.
func loadFixture(t *testing.T, dir, name string, cpuBucket, limited int) {
	t.Helper()
	type obj = map[string]any
	dist := func(bucket int) []any {
		counts := make([]string, bucket+1)
		for i := range counts {
			counts[i] = "0"
		}
		counts[bucket] = "1"
		return []any{obj{"points": []any{obj{"interval": obj{"endTime": "t1"}, "value": obj{"distributionValue": obj{
			"bucketOptions": obj{"linearBuckets": obj{"numFiniteBuckets": 100, "width": 0.01}}, "bucketCounts": counts}}}}}}
	}
	lat := func(n int, p99 float64) obj { return obj{"count": n, "p50_ms": 1, "p95_ms": 2, "p99_ms": p99} }
	route := obj{"count": 100, "p50_ms": 1, "p95_ms": 2, "p99_ms": 12,
		"windows": obj{"steady": lat(80, 10), "swap": lat(20, 20)}}
	trend := obj{"values": obj{"count": 100, "med": 3, "p(95)": 4, "p(99)": 5, "max": 6}}
	counter := func(n int) obj { return obj{"values": obj{"count": n}} }
	files := map[string]obj{
		"metrics-before": {"generation": 7, "routes": obj{}},
		"metrics-after":  {"generation": 7, "routes": obj{"/v1/lookup": route, "/v1/enrich": route}},
		"mixed": {"label": "cloud · test", "region_measured": "us-central1",
			"generation_by_bucket": []any{obj{"t_s": 0, "counts": obj{"7": 5}}},
			"metrics": obj{
				"http_req_duration{scenario:point}": trend, "http_req_duration{scenario:bulk}": trend,
				"http_req_duration{scenario:warmup}": trend, "status_2xx": counter(1000 - limited),
				"status_429": counter(limited), "swap_ok": counter(7), "iterations": counter(1000),
				"http_reqs": counter(1100), "server_heap_bytes": obj{"values": obj{"max": 300 << 20}},
			}},
		"monitoring": {"job_ok": true,
			"execution": obj{"name": "k6-load-x", "cpu": "1", "memory": "1Gi",
				"started_at": "2026-12-26T01:00:00Z", "completed_at": "2026-12-26T01:10:00Z"},
			"service": obj{
				"instance_count": []any{
					obj{"metric": obj{"labels": obj{"state": "active"}}, "points": []any{obj{"interval": obj{"endTime": "t1"}, "value": obj{"int64Value": "1"}}}},
					obj{"metric": obj{"labels": obj{"state": "idle"}}, "points": []any{obj{"interval": obj{"endTime": "t1"}, "value": obj{"int64Value": "0"}}}},
				},
				"memory_utilizations":    dist(50),
				"billable_instance_time": []any{obj{"points": []any{obj{"value": obj{"doubleValue": 500}}}}},
			},
			"job": obj{"cpu_utilizations": dist(cpuBucket), "memory_utilizations": dist(20)}},
	}
	for kind, v := range files {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		writeReportFile(t, filepath.Join(dir, name+"-"+kind+"-cloud.json"), string(raw))
	}
}

func TestLoadReport(t *testing.T) {
	dir := t.TempDir()
	loadFixture(t, dir, "2026-12-26", 95, 0)   // saturated client: invalid
	loadFixture(t, dir, "2026-12-26.2", 40, 3) // the first valid run
	loadFixture(t, dir, "2026-12-27", 40, 0)   // a better one, not to be preferred
	out := filepath.Join(t.TempDir(), "load.md")
	err := runLoadReport(context.Background(), []string{"-dir", dir, "-out", out, "-coldstart", coldFixture(t)}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(out) //nolint:gosec // the file just written
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Run `2026-12-26.2`",
		"| T2 | Swap-window p99 ≤ 1.5 × steady (R32) | not recorded by window | not collected | 2.00 × | **MISS** on handler time |",
		"| T1 | p50 ≤ 5 ms and p99 ≤ 25 ms, point lookups, steady (R32) | p50 3.00, p99 5.00 ms (all windows) | p50 not collected, p99 not collected ms | p50 1.00, p99 10.00 ms | **HIT** on handler time |",
		"| T4 | 429 count = 0 | 3 | **MISS** |",
		"| T5 | Error rate ≤ 0.1% (R39) | 0.300% | **MISS** |",
		"| T6 | Peak memory ≤ 850 MiB (R35) | 512 MiB | **HIT** |",
		"- `2026-12-26` is invalid: the client was saturated (k6 job CPU reached 95%).",
		"| `2026-12-26` | 1 | 95% | **no** | 0 | 0 | 512 | 1 |",
		"| `2026-12-26` | Handler time only | 10.00 | 20.00 | 12.00 |",
		"| Service vCPU (Monitoring `billable_instance_time` × 1 vCPU) | 500 vCPU-s | $0.000024 | $0.0120 |",
		"| Job `k6-load` vCPU | 600 vCPU-s | $0.000018 | $0.0108 |",
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the report has no %q", want)
		}
	}
}

// logFixture writes the request log and the server's log lines of run name: one
// swap at 01:05:00, and on the main instance lookups of 40 ms away from it and
// 200 ms beside it, bulk requests of 900 ms, and one lookup on another instance.
func logFixture(t *testing.T, dir, name string) {
	t.Helper()
	at := func(clock string) int64 {
		ts, err := time.Parse(time.RFC3339, "2026-12-26T"+clock+"Z")
		if err != nil {
			t.Fatal(err)
		}
		return ts.Unix()
	}
	var csv bytes.Buffer
	z := gzip.NewWriter(&csv)
	row := func(clock, path, instance string, ms float64) {
		if _, err := fmt.Fprintf(z, "%d,%s,%s,200,%g\n", at(clock), path, instance, ms); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := io.WriteString(z, "start_unix_s,path,instance,status,latency_ms\n"); err != nil {
		t.Fatal(err)
	}
	row("00:59:00", "/v1/lookup", "main", 9999) // before the run
	row("01:01:00", "/v1/lookup", "main", 40)
	row("01:02:00", "/v1/lookup", "main", 40)
	row("01:04:56", "/v1/lookup", "main", 200) // within 5 s of the swap
	row("01:05:05", "/v1/lookup", "main", 200)
	row("01:02:00", "/v1/enrich", "main", 900)
	row("01:05:01", "/v1/enrich", "main", 900)
	row("01:06:00", "/v1/lookup", "second", 7)
	row("01:06:00", "/metrics", "main", 5000) // not a query
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	writeReportFile(t, filepath.Join(dir, name+"-requestlog-cloud.csv.gz"), csv.String())
	writeReportFile(t, filepath.Join(dir, name+"-instances-cloud.jsonl"),
		`{"timestamp":"2026-12-26T01:05:00.000Z","event":"swap","load_ms":2600}`+"\n"+
			`{"timestamp":"2026-12-26T00:50:00.000Z","event":"coldload","load_ms":1400}`+"\n")
}

// The report carries the client, Cloud Run and handler-time columns itself, so
// writing it again keeps them.
func TestLoadReportThreeSources(t *testing.T) {
	dir := t.TempDir()
	loadFixture(t, dir, "2026-12-26", 40, 0)
	logFixture(t, dir, "2026-12-26")
	path := filepath.Join(dir, "2026-12-26-mixed-cloud.json")
	raw, err := os.ReadFile(path) //nolint:gosec // the fixture just written
	if err != nil {
		t.Fatal(err)
	}
	writeReportFile(t, path, strings.Replace(string(raw), `{`, `{"start":"2026-12-26T01:00:00Z","end":"2026-12-26T01:08:00Z",`, 1))

	out, cold := filepath.Join(t.TempDir(), "load.md"), coldFixture(t)
	report := func() string {
		if err := runLoadReport(context.Background(), []string{"-dir", dir, "-out", out, "-coldstart", cold}, io.Discard); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(out) //nolint:gosec // the file just written
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	first := report()
	for _, want := range []string{
		"- **R32** (warm and swap-window latency of point lookups): **MISSED**.", // the fixture's handler ratio is 2
		"- **R33** (bulk p99 ≤ 250 ms): **met on handler time, missed on Cloud Run request latency**.",
		"| T3 | Bulk p99 ≤ 250 ms (R33) | 5.00 ms | 900.00 ms | 12.00 ms | **HIT** on handler time, **MISS** on Cloud Run request latency |",
		"| `/v1/lookup` | steady | Cloud Run | 2 | 40.00 | 40.00 | 40.00 |",
		"| `/v1/lookup` | swap | Cloud Run | 2 | 200.00 | 200.00 | 200.00 |",
		"| `/v1/lookup` | swap | Handler time only | 20 | 1.00 | 2.00 | 20.00 |",
		"| Point lookups | not recorded | 5.00 × | 2.00 × |",
		"| Point lookups, all | Cloud Run | 4 | 40.00 | 200.00 | 200.00 | 200.00 |",
		"2600.00 ms at the median, 2600.00 ms at most (1 swaps)",
		"| `2026-12-26` | Cloud Run | 40.00 | 200.00 | 900.00 |",
	} {
		if !strings.Contains(first, want) {
			t.Errorf("the report has no %q", want)
		}
	}
	if again := report(); again != first {
		t.Error("writing the report again changed it")
	}
}

func TestRequirement(t *testing.T) {
	yes, no := true, false
	for _, c := range []struct {
		handler  bool
		platform *bool
		want     string
	}{
		{true, &no, "met on handler time, missed on Cloud Run request latency"},
		{true, &yes, "met"},
		{false, &no, "MISSED"},
		{false, nil, "MISSED on handler time; Cloud Run request latency not collected"},
	} {
		if got := requirement(c.handler, c.platform); got != c.want {
			t.Errorf("requirement(%v, %v) = %q, want %q", c.handler, c.platform, got, c.want)
		}
	}
}

func TestRunNames(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"2026-12-27", "2026-12-26.10", "2026-12-26", "2026-12-26.2"} {
		writeReportFile(t, filepath.Join(dir, name+"-metrics-before-cloud.json"), "{}")
	}
	got, err := runNames(dir)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"2026-12-26", "2026-12-26.2", "2026-12-26.10", "2026-12-27"}; !reflect.DeepEqual(got, want) {
		t.Errorf("runs %v, want %v", got, want)
	}
}

func TestLoadReportSnapshots(t *testing.T) {
	route := func(n uint64) map[string]routeSnapshot {
		s := routeSnapshot{latencyReport: latencyReport{Count: n}}
		return map[string]routeSnapshot{routeLookup: s, routeEnrich: s}
	}
	r := &loadRun{after: metricsSnapshot{Routes: route(5)}, summary: &k6Summary{ServerMetrics: &metricsSnapshot{Routes: route(500)}}}
	used, by, other, _ := r.snapshots()
	if used != r.summary.ServerMetrics || by != jobScrape || other != &r.after {
		t.Errorf("used %q, want the job's scrape, which counted more", by)
	}
	r.summary.ServerMetrics.Routes = route(5)
	if used, by, _, _ = r.snapshots(); used != &r.after || by != operatorScrape {
		t.Errorf("used %q, want the operator's scrape on a tie", by)
	}
}
