package metrics

import (
	"math"
	"sync/atomic"
	"time"
)

// Bucket i holds the durations in (BucketUpper(i-1), BucketUpper(i)], with
// BucketUpper(i) = 1 µs × 2^(i/4), so a bucket is about 19% wide. Bucket 0
// holds everything up to 1 µs. The last bound is the first at or above 60 s;
// anything longer is counted in it.
const histBuckets = 105

// Histogram is a log-bucket latency histogram. The zero value is ready to use.
// Any number of goroutines may call Observe and the readers.
type Histogram struct {
	counts [histBuckets]atomic.Uint64
}

// BucketUpper is the upper bound of bucket i.
func BucketUpper(i int) time.Duration {
	return time.Duration(float64(time.Microsecond) * math.Pow(2, float64(i)/4))
}

// BucketOf is the bucket that holds d.
func BucketOf(d time.Duration) int {
	if d <= time.Microsecond {
		return 0
	}
	i := int(math.Ceil(4 * math.Log2(float64(d)/float64(time.Microsecond))))
	return min(i, histBuckets-1)
}

// Observe counts one duration.
func (h *Histogram) Observe(d time.Duration) {
	h.counts[BucketOf(d)].Add(1)
}

// Count is the number of observations.
func (h *Histogram) Count() uint64 {
	var n uint64
	for i := range h.counts {
		n += h.counts[i].Load()
	}
	return n
}

// Quantile estimates the q-quantile (0 < q <= 1) by linear interpolation
// inside the bucket that holds it, so it is off by at most that bucket's
// width. It is 0 when nothing has been observed.
func (h *Histogram) Quantile(q float64) time.Duration {
	var snap [histBuckets]uint64
	var total uint64
	for i := range h.counts {
		snap[i] = h.counts[i].Load()
		total += snap[i]
	}
	if total == 0 {
		return 0
	}
	rank := min(max(q, 0), 1) * float64(total)
	var below uint64
	for i, n := range snap {
		if n == 0 || float64(below+n) < rank {
			below += n
			continue
		}
		var lower time.Duration
		if i > 0 {
			lower = BucketUpper(i - 1)
		}
		frac := max(rank-float64(below), 0) / float64(n)
		return lower + time.Duration(frac*float64(BucketUpper(i)-lower))
	}
	return BucketUpper(histBuckets - 1) // not reached: rank <= total
}
