// Package metrics holds measurement helpers shared by the benchmark harness.
package metrics

import (
	"errors"
	"runtime"
)

// ErrNoRetained means a build retained no measurable heap, which can only be
// a measurement error: every structure under test holds at least its header.
var ErrNoRetained = errors.New("metrics: build retained no heap bytes")

// MeasureBytes returns what build returns and the heap bytes it retains: the
// difference in runtime.MemStats.HeapAlloc between two full collections run
// before build and two run after it. The result and build itself, and so
// every input build captures, are kept alive until the second reading;
// otherwise inputs that die during the measurement are subtracted from it. It is the one memory measurement for the index and every
// baseline; constructors never collect themselves, so building costs the same
// whether or not it is measured.
//
// The heap of the whole process is measured, so the caller must not run other
// goroutines that allocate or free, and inputs that exist before build
// (changes, the set table) are not counted.
func MeasureBytes[T any](build func() T) (T, int64, error) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&before)
	v := build()
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(v)
	runtime.KeepAlive(build)
	if after.HeapAlloc <= before.HeapAlloc {
		return v, 0, ErrNoRetained
	}
	return v, int64(after.HeapAlloc - before.HeapAlloc), nil //nolint:gosec // a heap delta fits int64
}
