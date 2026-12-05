package bench

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/baseline"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
)

// Inputs come from RR_BENCH_DIR (written by `rrtool benchprep`); sizes from
// RR_BENCH_SIZES (default 1,3,7). A size without inputs, a structure that
// does not run at a size, and a B2 the memory guard refuses are reported as
// skipped sub-benchmarks with the reason.
//
//	RR_BENCH_DIR=data/bench go test -run='^$' -bench=. -benchmem -count=10 -timeout 0 ./bench

const (
	warmup     = 100_000         // lookups before timing,
	warmupTime = 2 * time.Second // or this long, whichever ends first (B2b at k = 1M replays for milliseconds)
	check      = 1_000           // queries checked against the index before timing
)

func benchEnv(b *testing.B) (string, []int) {
	dir := os.Getenv(EnvDir)
	if dir == "" {
		b.Skipf("%s is not set: run `make bench`, or `rrtool benchprep` and set it", EnvDir)
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() { //nolint:gosec // operator-supplied benchmark directory
		b.Fatalf("%s=%s is not a directory (a relative path is relative to ./bench; use an absolute one)", EnvDir, dir)
	}
	s := os.Getenv("RR_BENCH_SIZES")
	if s == "" {
		s = "1,3,7"
	}
	sizes, err := ParseSizes(s)
	if err != nil {
		b.Fatal(err)
	}
	return dir, sizes
}

func name(s Structure, days int) string { return fmt.Sprintf("struct=%s/size=%s", s.Name, Size(days)) }

// skipAll reports every structure of a size as skipped, for reason.
func skipAll(b *testing.B, days int, reason string) {
	for _, s := range Structures() {
		b.Run(name(s, days), func(b *testing.B) { b.Skip(reason) })
	}
}

// BenchmarkLookup is the headline: the pre-registered 70/20/10 query mix.
func BenchmarkLookup(b *testing.B) { benchLookup(b, MixHeadline) }

// BenchmarkLookupMiss is supplementary: the miss-heavy mix (half misses).
func BenchmarkLookupMiss(b *testing.B) { benchLookup(b, MixMiss) }

func benchLookup(b *testing.B, mix string) {
	dir, sizes := benchEnv(b)
	for _, days := range sizes {
		in, err := Load(dir, days)
		if err == nil {
			var qs []oracle.Query
			if qs, _, err = LoadQueries(dir, mix, days); err == nil {
				lookupSize(b, in, qs, days)
				continue
			}
		}
		if !errors.Is(err, ErrNoInput) {
			b.Fatal(err)
		}
		skipAll(b, days, err.Error())
	}
}

// lookupSize builds one structure at a time, measures it, checks it against
// the index, and times it; each is freed before the next is built.
func lookupSize(b *testing.B, in *Input, qs []oracle.Query, days int) {
	events := Events(in)
	var want []Answer
	for _, s := range Structures() {
		if !s.Runs(days) {
			b.Run(name(s, days), func(b *testing.B) { b.Skipf("%s runs at 1d and 3d only (R43)", s.Name) })
			continue
		}
		built, err := s.Measure(in)
		if errors.Is(err, baseline.ErrOverBudget) {
			b.Run(name(s, days), func(b *testing.B) { b.Skipf("memory guard refused (extrapolated, not measured): %v", err) })
			continue
		}
		if err != nil {
			b.Fatal(err)
		}
		cq := qs[:min(check, len(qs))]
		switch {
		case s.Name == "rr":
			want = Record(built.Lookup, cq)
		case s.Exact:
			if n, first := Check(want, built.Lookup, cq); n > 0 {
				b.Fatalf("%s: %d of %d answers differ from the index's; first: %s", s.Name, n, len(cq), first)
			}
		}
		b.Run(name(s, days), func(b *testing.B) {
			lookup := built.Lookup
			began := time.Now()
			for i := 0; i < min(warmup, len(qs)) && time.Since(began) < warmupTime; i++ {
				lookup(qs[i].IP, qs[i].T)
			}
			b.ReportAllocs()
			sink, i := 0, 0
			for b.Loop() {
				q := &qs[i]
				if i++; i == len(qs) {
					i = 0
				}
				if _, o, ok := lookup(q.IP, q.T); ok {
					sink += len(o)
				}
			}
			runtime.KeepAlive(sink)
			b.ReportMetric(float64(built.Bytes)/float64(events), "bytes/event")
			b.ReportMetric(float64(built.Bytes)/1e6, "MB")
		})
	}
}

// BenchmarkBuild times each constructor on the same input. B2 is built once
// with its memory guard first and timed only if the guard admits it; timed
// builds run with the guard off, so no structure pays forced collections.
func BenchmarkBuild(b *testing.B) {
	dir, sizes := benchEnv(b)
	for _, days := range sizes {
		in, err := Load(dir, days)
		if errors.Is(err, ErrNoInput) {
			skipAll(b, days, err.Error())
			continue
		}
		if err != nil {
			b.Fatal(err)
		}
		for _, s := range Structures() {
			if !s.Runs(days) {
				b.Run(name(s, days), func(b *testing.B) { b.Skipf("%s runs at 1d and 3d only (R43)", s.Name) })
				continue
			}
			if s.Name == "b2" {
				_, _, err := s.Build(in, true)
				if errors.Is(err, baseline.ErrOverBudget) {
					b.Run(name(s, days), func(b *testing.B) { b.Skipf("memory guard refused (extrapolated, not measured): %v", err) })
					continue
				}
				if err != nil {
					b.Fatal(err)
				}
			}
			b.Run(name(s, days), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, _, err := s.Build(in, false); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
