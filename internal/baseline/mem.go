package baseline

import (
	"runtime"
)

// MeasureBytes measures the retained heap delta across build by running two GC
// cycles before and after construction and reading runtime.MemStats.HeapAlloc.
func MeasureBytes[T any](build func() T) (T, int64) {
	runtime.GC()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	v := build()
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(v)
	if after.HeapAlloc <= before.HeapAlloc {
		return v, 0
	}
	return v, int64(after.HeapAlloc - before.HeapAlloc) //nolint:gosec // heap delta fits int64
}
