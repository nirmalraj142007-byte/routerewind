package main

// Cloud Run's request log of a load-test run, for loadreport's "Cloud Run"
// columns. scripts/requestlog.sh saves the two files read here.

import (
	"bufio"
	"compress/gzip"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"time"
)

// swapWindowS matches metrics' swap window: a request is in it when any part of
// it is within this long of a swap.
const swapWindowS = 5.0

type loggedRequest struct {
	start     float64 // arrival, Unix seconds
	path      string
	instance  string
	latencyMs float64
}

// logStats are exact percentiles (nearest rank) of logged latencies.
type logStats struct {
	n                  int
	p50, p95, p99, max float64
}

func statsOf(ms []float64) logStats {
	if len(ms) == 0 {
		return logStats{}
	}
	s := slices.Clone(ms)
	slices.Sort(s)
	at := func(q float64) float64 { return s[max(int(math.Ceil(q*float64(len(s))))-1, 0)] }
	return logStats{n: len(s), p50: at(0.50), p95: at(0.95), p99: at(0.99), max: s[len(s)-1]}
}

// logWindows are one route's logged latencies on one instance.
type logWindows struct{ steady, swap, all logStats }

// requestLog is the platform's view of a run: the instance that served most of
// its queries, and every other instance together.
type requestLog struct {
	lookup, enrich           logWindows
	otherLookup, otherEnrich logStats
}

// summariseLog splits the queries that arrived in [from, to] by route, by
// instance and, around the swaps (Unix seconds), by window.
func summariseLog(requests []loggedRequest, swaps []float64, from, to float64) *requestLog {
	var in []loggedRequest
	served := map[string]int{}
	for _, r := range requests {
		if (r.path != routeLookup && r.path != routeEnrich) || r.start < from || r.start > to {
			continue
		}
		in = append(in, r)
		served[r.instance]++
	}
	if len(in) == 0 {
		return nil
	}
	main := ""
	for id, n := range served {
		if main == "" || n > served[main] || (n == served[main] && id < main) {
			main = id
		}
	}
	type split struct{ steady, swap, all, other []float64 }
	by := map[string]*split{routeLookup: {}, routeEnrich: {}}
	for _, r := range in {
		s := by[r.path]
		if r.instance != main {
			s.other = append(s.other, r.latencyMs)
			continue
		}
		s.all = append(s.all, r.latencyMs)
		end := r.start + r.latencyMs/1000
		if slices.ContainsFunc(swaps, func(at float64) bool { return end >= at-swapWindowS && r.start <= at+swapWindowS }) {
			s.swap = append(s.swap, r.latencyMs)
		} else {
			s.steady = append(s.steady, r.latencyMs)
		}
	}
	windows := func(s *split) logWindows {
		return logWindows{steady: statsOf(s.steady), swap: statsOf(s.swap), all: statsOf(s.all)}
	}
	return &requestLog{
		lookup: windows(by[routeLookup]), enrich: windows(by[routeEnrich]),
		otherLookup: statsOf(by[routeLookup].other), otherEnrich: statsOf(by[routeEnrich].other),
	}
}

func readRequestCSV(path string) ([]loggedRequest, error) {
	f, err := os.Open(path) //nolint:gosec // an evidence file the operator names
	if err != nil {
		return nil, fmt.Errorf("request log: %w", err)
	}
	defer func() { _ = f.Close() }()
	z, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c := csv.NewReader(z)
	c.FieldsPerRecord = 5
	var out []loggedRequest
	for line := 1; ; line++ {
		row, err := c.Read()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if line == 1 {
			continue // the header
		}
		start, err1 := strconv.ParseFloat(row[0], 64)
		latency, err2 := strconv.ParseFloat(row[4], 64)
		if err := errors.Join(err1, err2); err != nil {
			return nil, fmt.Errorf("%s: line %d: %w", path, line, err)
		}
		out = append(out, loggedRequest{start: start, path: row[1], instance: row[2], latencyMs: latency})
	}
}

func unixSeconds(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

type loggedSwap struct{ at, loadMs float64 }

// readSwaps returns the swaps the server logged: when, in Unix seconds, and how
// long the load took.
func readSwaps(path string) ([]loggedSwap, error) {
	f, err := os.Open(path) //nolint:gosec // an evidence file the operator names
	if err != nil {
		return nil, fmt.Errorf("instance log: %w", err)
	}
	defer func() { _ = f.Close() }()
	var out []loggedSwap
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		var e struct {
			Timestamp time.Time `json:"timestamp"`
			Event     string    `json:"event"`
			LoadMs    float64   `json:"load_ms"`
		}
		if err := json.Unmarshal(lines.Bytes(), &e); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if e.Event == "swap" {
			out = append(out, loggedSwap{at: unixSeconds(e.Timestamp), loadMs: e.LoadMs})
		}
	}
	if err := lines.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return out, nil
}
