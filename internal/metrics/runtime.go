package metrics

import (
	"math"
	"runtime/metrics"
)

// RuntimeStats is a reading of the Go runtime (runtime/metrics).
type RuntimeStats struct {
	Goroutines    uint64  `json:"goroutines"`
	HeapBytes     uint64  `json:"heap_bytes"` // live and not yet swept objects
	GCCycles      uint64  `json:"gc_cycles"`
	GCPauseP99Ms  float64 `json:"gc_pause_p99_ms"`
	GCCPUFraction float64 `json:"gc_cpu_fraction"` // of all CPU time available
}

// ReadRuntime reads the current runtime metrics. A metric the runtime does not
// provide stays 0.
func ReadRuntime() RuntimeStats {
	s := []metrics.Sample{
		{Name: "/sched/goroutines:goroutines"},
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/gc/cycles/total:gc-cycles"},
		{Name: "/gc/pauses:seconds"},
		{Name: "/cpu/classes/gc/total:cpu-seconds"},
		{Name: "/cpu/classes/total:cpu-seconds"},
	}
	metrics.Read(s)

	u := func(i int) uint64 {
		if s[i].Value.Kind() != metrics.KindUint64 {
			return 0
		}
		return s[i].Value.Uint64()
	}
	f := func(i int) float64 {
		if s[i].Value.Kind() != metrics.KindFloat64 {
			return 0
		}
		return s[i].Value.Float64()
	}
	r := RuntimeStats{Goroutines: u(0), HeapBytes: u(1), GCCycles: u(2)}
	if s[3].Value.Kind() == metrics.KindFloat64Histogram {
		r.GCPauseP99Ms = 1000 * histQuantile(s[3].Value.Float64Histogram(), 0.99)
	}
	if total := f(5); total > 0 {
		r.GCCPUFraction = f(4) / total
	}
	return r
}

// histQuantile is the upper bound of the bucket of h that holds the
// q-quantile (its lower bound if the upper one is infinite), 0 if h is empty.
func histQuantile(h *metrics.Float64Histogram, q float64) float64 {
	var total uint64
	for _, n := range h.Counts {
		total += n
	}
	if total == 0 {
		return 0
	}
	rank := uint64(math.Ceil(q * float64(total)))
	var seen uint64
	for i, n := range h.Counts {
		if seen += n; seen >= rank {
			if upper := h.Buckets[i+1]; !math.IsInf(upper, 1) {
				return upper
			}
			return h.Buckets[i]
		}
	}
	return 0
}
