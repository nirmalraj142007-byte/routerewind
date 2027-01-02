package bench

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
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
// RR_BENCH_STRUCTS (e.g. b0trie,rr) picks the structures and their order.
//
//	RR_BENCH_DIR=data/bench go test -run='^$' -bench=. -benchmem -count=10 -timeout 0 ./bench

const (
	warmup     = 100_000         // lookups before timing,
	warmupTime = 2 * time.Second // or this long, whichever ends first (B2b at k = 1M replays for milliseconds)
	check      = 1_000           // queries checked against the index before timing
)

func benchEnv(b testing.TB) (string, []int) {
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

const envStructs = "RR_BENCH_STRUCTS"

func structures(b *testing.B) []Structure {
	ss, err := Select(os.Getenv(envStructs))
	if err != nil {
		b.Fatal(err)
	}
	return ss
}

// selected reports whether -bench can match a structure's sub-benchmark at a
// size, so a filtered run (a profile of one structure) builds nothing else.
// go test matches each /-separated part of the pattern against that part of
// the name; the first is the Benchmark function's.
func selected(s Structure, days int) bool {
	f := flag.Lookup("test.bench")
	if f == nil {
		return true
	}
	if strings.Contains(f.Value.String(), "|") {
		return true // alternatives: let go test sort them out
	}
	pats := strings.Split(f.Value.String(), "/")[1:]
	for i, part := range strings.Split(name(s, days), "/") {
		if i >= len(pats) {
			break
		}
		if ok, err := regexp.MatchString(pats[i], part); err == nil && !ok {
			return false
		}
	}
	return true
}

func anySelected(days int) bool {
	return slices.ContainsFunc(Structures(), func(s Structure) bool { return selected(s, days) })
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
		if !anySelected(days) {
			continue
		}
		in, err := LoadStream(dir, days)
		if err == nil {
			var qs []oracle.Query
			if qs, _, err = LoadQueries(dir, mix, days); err == nil {
				lookupSize(b, dir, in, qs, days)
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
func lookupSize(b *testing.B, dir string, in *Input, qs []oracle.Query, days int) {
	events := Events(in)
	ss := structures(b)
	var want []Answer
	if os.Getenv(envStructs) != "" { // the index may come later, or not at all
		var err error
		if want, err = Reference(in, qs[:min(check, len(qs))]); err != nil {
			b.Fatal(err)
		}
	}
	for _, s := range ss {
		if !selected(s, days) {
			continue
		}
		if !s.Runs(days) {
			b.Run(name(s, days), func(b *testing.B) { b.Skipf("%s runs at 1d and 3d only (R43)", s.Name) })
			continue
		}
		withDaily(b, s, in, dir)
		built, err := s.Measure(in)
		in.Daily = nil
		if errors.Is(err, baseline.ErrOverBudget) {
			b.Run(name(s, days), func(b *testing.B) { b.Skipf("memory guard refused (extrapolated, not measured): %v", err) })
			continue
		}
		if err != nil {
			b.Fatal(err)
		}
		runtime.GC() // the build's garbage; the timed loop allocates nothing
		cq := qs[:min(check, len(qs))]
		switch {
		case s.Name == "rr":
			want = Record(built.Lookup, cq)
		case s.Exact && want != nil: // nil when -bench leaves the index out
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

// withDaily gives in B3's snapshots if s is B3. They are more than all the
// other inputs together at 28 days, so nothing else is built beside them.
func withDaily(b *testing.B, s Structure, in *Input, dir string) {
	if s.Name != "b3daily" {
		return
	}
	d, err := LoadDaily(dir, in.Days)
	if err != nil {
		b.Fatal(err)
	}
	in.Daily = d
}

// BenchmarkBuild times each constructor on the same input. B2 and B2b are built once
// with their memory guard first and timed only if the guard admits it; timed
// builds run with the guard off, so no structure pays forced collections.
func BenchmarkBuild(b *testing.B) {
	dir, sizes := benchEnv(b)
	for _, days := range sizes {
		if !anySelected(days) {
			continue
		}
		in, err := LoadStream(dir, days)
		if errors.Is(err, ErrNoInput) {
			skipAll(b, days, err.Error())
			continue
		}
		if err != nil {
			b.Fatal(err)
		}
		for _, s := range structures(b) {
			if !selected(s, days) {
				continue
			}
			if !s.Runs(days) {
				b.Run(name(s, days), func(b *testing.B) { b.Skipf("%s runs at 1d and 3d only (R43)", s.Name) })
				continue
			}
			if s.Guarded {
				_, _, err := s.Build(in, true)
				if errors.Is(err, baseline.ErrOverBudget) {
					b.Run(name(s, days), func(b *testing.B) { b.Skipf("memory guard refused (extrapolated, not measured): %v", err) })
					continue
				}
				if err != nil {
					b.Fatal(err)
				}
			}
			withDaily(b, s, in, dir)
			b.Run(name(s, days), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, _, err := s.Build(in, false); err != nil {
						b.Fatal(err)
					}
				}
			})
			in.Daily = nil
		}
	}
}
