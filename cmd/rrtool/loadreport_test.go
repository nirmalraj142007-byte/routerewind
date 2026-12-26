package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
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
		"| T2 | Swap-window p99 ≤ 1.5 × steady (R32) | 2.00 × | **MISS** |",
		"| T1 | Server p50 ≤ 5 ms and p99 ≤ 25 ms (R32) | p50 1.00 ms, p99 10.00 ms | **HIT** |",
		"| T4 | 429 count = 0 | 3 | **MISS** |",
		"| T5 | Error rate ≤ 0.1% (R39) | 0.300% | **MISS** |",
		"| T6 | Peak memory ≤ 850 MiB (R35) | 512 MiB | **HIT** |",
		"- `2026-12-26` is invalid: the client was saturated (k6 job CPU reached 95%).",
		"| `2026-12-26` | 1 | 95% | **no** | 10.00 | 20.00 | 12.00 | 0 | 0 | 512 | 1 |",
		"| Service vCPU (Monitoring `billable_instance_time` × 1 vCPU) | 500 vCPU-s | $0.000024 | $0.0120 |",
		"| Job `k6-load` vCPU | 600 vCPU-s | $0.000018 | $0.0108 |",
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the report has no %q", want)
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
