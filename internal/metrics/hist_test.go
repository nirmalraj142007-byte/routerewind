package metrics

import (
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

func TestHistogramQuantile(t *testing.T) {
	// Known distributions: the estimate must be within one bucket of the
	// exact quantile of the same sample.
	rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // a seeded sample, not a secret
	dists := map[string]func(i int) time.Duration{
		"uniform": func(i int) time.Duration { return time.Duration(i+1) * time.Microsecond },
		"lognorm": func(int) time.Duration {
			return time.Duration(math.Exp(rng.NormFloat64()*1.5) * float64(time.Millisecond))
		},
		"constant": func(int) time.Duration { return 3 * time.Millisecond },
		"bimodal": func(i int) time.Duration {
			if i%50 == 0 {
				return 2 * time.Second
			}
			return 40 * time.Microsecond
		},
	}
	for name, next := range dists {
		var h Histogram
		xs := make([]time.Duration, 10_000)
		for i := range xs {
			xs[i] = next(i)
			h.Observe(xs[i])
		}
		slices.Sort(xs)
		if got := h.Count(); got != uint64(len(xs)) {
			t.Errorf("%s: Count = %d, want %d", name, got, len(xs))
		}
		for _, q := range []float64{0.5, 0.95, 0.99, 1} {
			exact := xs[int(math.Ceil(q*float64(len(xs))))-1]
			got := h.Quantile(q)
			if d := BucketOf(got) - BucketOf(exact); d < -1 || d > 1 {
				t.Errorf("%s p%v = %v (bucket %d), exact %v (bucket %d)",
					name, q*100, got, BucketOf(got), exact, BucketOf(exact))
			}
		}
	}
}

func TestHistogramBounds(t *testing.T) {
	var h Histogram
	if got := h.Quantile(0.99); got != 0 {
		t.Errorf("empty Quantile = %v, want 0", got)
	}
	if last := BucketUpper(histBuckets - 1); last < time.Minute || BucketUpper(histBuckets-2) >= time.Minute {
		t.Errorf("last bound = %v, want the first at or above 60 s", last)
	}
	for _, d := range []time.Duration{-1, 0, time.Nanosecond, time.Microsecond, time.Millisecond, time.Minute, time.Hour} {
		i := BucketOf(d)
		if i < 0 || i >= histBuckets {
			t.Fatalf("BucketOf(%v) = %d", d, i)
		}
		if i < histBuckets-1 && d > BucketUpper(i) {
			t.Errorf("%v is above the bound %v of its bucket", d, BucketUpper(i))
		}
		h.Observe(d)
	}
	if got := h.Quantile(1); got > BucketUpper(histBuckets-1) {
		t.Errorf("Quantile(1) = %v above the last bound", got)
	}
}

func TestReadRuntime(t *testing.T) {
	r := ReadRuntime()
	if r.Goroutines == 0 || r.HeapBytes == 0 {
		t.Errorf("ReadRuntime = %+v, want goroutines and heap bytes", r)
	}
}
