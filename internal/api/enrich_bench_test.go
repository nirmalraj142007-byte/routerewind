package api

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/bench"
	"github.com/nirmalraj142007-byte/routerewind/internal/config"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
)

// enrichBenchWorkers is the worker count of the bulk benchmark (P8: 8 cores).
const enrichBenchWorkers = 8

// BenchmarkEnrich is bulk enrichment throughput (V12, P8): (IP, time) pairs
// answered per second by lookupAll, the function POST /v1/enrich calls, with
// no HTTP and no JSON around it. It is here and not in bench/ because
// lookupAll is not exported, and a copy of its worker loop would measure the
// copy.
//
// One op is one request of the API's largest size, 10,000 pairs, cut from the
// saved headline queries in order. lookupAll starts min(GOMAXPROCS,
// ceil(10,000/1,024) = 10) workers, so GOMAXPROCS=8 gives the 8. Inputs and
// sizes come from RR_BENCH_DIR and RR_BENCH_SIZES (default 28):
//
//	RR_BENCH_DIR=$PWD/data/bench go test -run='^$' -bench='^BenchmarkEnrich$' -benchmem -count=20 -cpu 8 -timeout 0 ./internal/api
func BenchmarkEnrich(b *testing.B) {
	dir := os.Getenv(bench.EnvDir)
	if dir == "" {
		b.Skipf("%s is not set: `rrtool benchprep` writes the inputs", bench.EnvDir)
	}
	list := os.Getenv("RR_BENCH_SIZES")
	if list == "" {
		list = "28"
	}
	sizes, err := bench.ParseSizes(list)
	if err != nil {
		b.Fatal(err)
	}
	for _, days := range sizes {
		name := fmt.Sprintf("size=%s/workers=%d", bench.Size(days), enrichBenchWorkers)
		in, err := bench.LoadStream(dir, days)
		if errors.Is(err, bench.ErrNoInput) {
			b.Run(name, func(b *testing.B) { b.Skip(err) })
			continue
		}
		if err != nil {
			b.Fatal(err)
		}
		saved, _, err := bench.LoadQueries(dir, bench.MixHeadline, days)
		if err != nil {
			b.Fatal(err)
		}
		ix, err := index.Build(in.Base, in.End, in.Changes, in.Sets, nil)
		if err != nil {
			b.Fatal(err)
		}
		peers := in.Peers
		in = nil //nolint:ineffassign,wastedassign // frees the change stream
		qs := make([]enrichQuery, len(saved))
		for i, q := range saved {
			qs[i] = enrichQuery{q.IP, q.T}
		}
		saved = nil //nolint:ineffassign,wastedassign // as above
		b.Run(name, func(b *testing.B) { benchEnrich(b, ix, peers, qs) })
	}
}

func benchEnrich(b *testing.B, ix *index.Index, peers int, qs []enrichQuery) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(enrichBenchWorkers))
	s := &server{cfg: config.Config{}, lookupOf: func(ix *index.Index) lookupFunc { return ix.Lookup }}
	ctx := context.Background()
	requests := len(qs) / maxEnrichPairs
	if requests == 0 {
		b.Fatalf("%d saved queries, want at least %d", len(qs), maxEnrichPairs)
	}
	request := func(i int) []enrichQuery {
		lo := i % requests * maxEnrichPairs
		return qs[lo : lo+maxEnrichPairs]
	}

	// The first request's answers are the index's own; and one pass over the
	// queries warms the caches.
	got, err := s.lookupAll(ctx, ix, peers, request(0), "current", false)
	if err != nil {
		b.Fatal(err)
	}
	for i, q := range request(0) {
		want, err := ix.Lookup(q.ip, q.t)
		if err != nil {
			b.Fatal(err)
		}
		if want.Found != (got[i].Prefix != nil) || want.Found && (*got[i].Prefix != want.Prefix.String() || !slices.Equal(got[i].Origins, want.Origins)) {
			b.Fatalf("pair %d (%v at %d): got %+v, the index says %+v", i, q.ip, q.t, got[i], want)
		}
	}
	for i := range requests {
		if _, err := s.lookupAll(ctx, ix, peers, request(i), "current", false); err != nil {
			b.Fatal(err)
		}
	}
	runtime.GC()

	b.ReportAllocs()
	i := 0
	for b.Loop() {
		if got, err = s.lookupAll(ctx, ix, peers, request(i), "current", false); err != nil {
			b.Fatal(err)
		}
		i++
	}
	runtime.KeepAlive(got)
	b.ReportMetric(float64(i)*maxEnrichPairs/b.Elapsed().Seconds(), "pairs/s")
}
