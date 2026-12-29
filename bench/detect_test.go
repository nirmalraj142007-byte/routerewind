package bench

import (
	"context"
	"errors"
	"runtime"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/detect"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
)

// BenchmarkDetect times one conflict sweep over a size's whole window and
// counts its allocations (R48, V21): the call `rrtool detect` and `rrtool
// triage` make, on the index of the same input as every other benchmark here.
// Ranking is not included.
func BenchmarkDetect(b *testing.B) {
	dir, sizes := benchEnv(b)
	for _, days := range sizes {
		name := "size=" + Size(days)
		in, err := LoadStream(dir, days)
		if errors.Is(err, ErrNoInput) {
			b.Run(name, func(b *testing.B) { b.Skip(err) })
			continue
		}
		if err != nil {
			b.Fatal(err)
		}
		ix, err := index.Build(in.Base, in.End, in.Changes, in.Sets, nil)
		if err != nil {
			b.Fatal(err)
		}
		in = nil //nolint:ineffassign,wastedassign // frees the change stream
		runtime.GC()
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			var st detect.Stats
			for b.Loop() {
				if _, st, err = detect.Detect(context.Background(), ix, ix.Base, ix.End, detect.Options{}); err != nil {
					b.Fatal(err)
				}
			}
			if st.Truncated {
				b.Fatal("the output cap was reached: this is not the whole sweep")
			}
			b.ReportMetric(float64(st.Conflicts), "conflicts")
			b.ReportMetric(float64(st.Prefixes), "prefixes")
		})
	}
}
