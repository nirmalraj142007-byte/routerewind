package metrics

import (
	"bufio"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
)

// PhysicalRAM returns the machine's total memory in bytes, from /proc/meminfo
// (Linux only).
func PhysicalRAM() (int64, error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, fmt.Errorf("metrics: physical RAM: %w", err)
	}
	defer func() { _ = f.Close() }() // read-only
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok || k != "MemTotal" {
			continue
		}
		kb, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("metrics: physical RAM: %w", err)
		}
		return kb << 10, nil
	}
	if err := sc.Err(); err != nil {
		return 0, fmt.Errorf("metrics: physical RAM: %w", err)
	}
	return 0, errors.New("metrics: physical RAM: no MemTotal in /proc/meminfo")
}

// MemoryBudget returns frac of the memory limit: GOMEMLIMIT when one is set,
// else physical RAM. from says which.
func MemoryBudget(frac float64) (budget int64, from string, err error) {
	if lim := debug.SetMemoryLimit(-1); lim != math.MaxInt64 {
		return int64(frac * float64(lim)), "GOMEMLIMIT", nil
	}
	ram, err := PhysicalRAM()
	if err != nil {
		return 0, "", err
	}
	return int64(frac * float64(ram)), "physical RAM", nil
}

// HeapAlloc collects garbage twice and returns the live heap bytes.
func HeapAlloc() uint64 {
	var ms runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}
