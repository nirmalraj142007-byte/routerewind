package bench

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
)

// TestForestDepth builds the index of every size whose inputs are in
// RR_BENCH_DIR (skipped without them, as in CI) and records the prefix
// forest's depth on real data: the most prefixes one Lookup walks (d, the
// innermost and the root included) and how many prefixes sit at each depth.
// IPv4 chains longer than 32 fail the test.
//
//	RR_BENCH_DIR=$PWD/data/bench RR_BENCH_SIZES=7 go test ./bench -run TestForestDepth -v
func TestForestDepth(t *testing.T) {
	dir, sizes := benchEnv(t)
	for _, days := range sizes {
		in, err := Load(dir, days)
		if errors.Is(err, ErrNoInput) {
			t.Logf("size=%s: no input: %v", Size(days), err)
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		ix, err := index.Build(in.Base, in.End, in.Changes, in.Sets, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := ix.CheckForest(); err != nil {
			t.Fatal(err)
		}
		v4, v6 := ix.Depth()
		// Prefixes per depth, from the parents (Parent[i] < i).
		depth := make([]int, len(ix.Parent))
		var hist []int
		for i, p := range ix.Parent {
			depth[i] = 1
			if p >= 0 {
				depth[i] = depth[p] + 1
			}
			for len(hist) <= depth[i] {
				hist = append(hist, 0)
			}
			hist[depth[i]]++
		}
		var b strings.Builder
		for d := 1; d < len(hist); d++ {
			fmt.Fprintf(&b, " d=%d:%d", d, hist[d])
		}
		t.Logf("local · size=%s · from=%s · P=%d · max depth IPv4=%d IPv6=%d · prefixes by depth:%s",
			Size(days), in.From, len(ix.Prefixes), v4, v6, b.String())
		if v4 > 32 {
			t.Errorf("size=%s: IPv4 depth %d exceeds 32", Size(days), v4)
		}
	}
}
