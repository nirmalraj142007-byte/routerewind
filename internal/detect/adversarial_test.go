package detect

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// adversarial holds the parameters in testdata/adversarial-slash8.json.
type adversarial struct {
	Seed                   uint64 `json:"seed"`
	Base                   int64  `json:"base"`
	WindowSeconds          int64  `json:"window_seconds"`
	Parent                 string `json:"parent"`
	ParentEvents           int    `json:"parent_events"`
	Children               int    `json:"children"`
	ChildBits              int    `json:"child_bits"`
	ChildAnnouncementsMin  int    `json:"child_announcements_min"`
	ChildAnnouncementsMax  int    `json:"child_announcements_max"`
	AnnouncementSecondsMax int64  `json:"announcement_seconds_max"`
	MaxSeconds             int    `json:"max_seconds"`
	MaxSteps               int64  `json:"max_steps"`
	NoGallopTimeoutSeconds int    `json:"nogallop_timeout_seconds"`
}

// slash8 builds the adversarial index: the parent alternates between two
// origins ParentEvents times across the window (one change every ~2 s);
// each child is announced by a third origin a few times, a few seconds
// each, and withdrawn in between, so every announcement conflicts with the
// one or two parent segments it overlaps and a plain two-pointer walk still
// crosses all of the parent's segments for every child.
func slash8(t *testing.T, a adversarial) (*index.Index, int) {
	t.Helper()
	rng := rand.New(rand.NewPCG(a.Seed, a.Seed^0x9e3779b97f4a7c15)) //nolint:gosec // test data, not security
	sets := [][]uint32{nil, {64496}, {64497}, {64511}}
	parent := netip.MustParsePrefix(a.Parent)
	var cs []reduce.Change
	stride := a.WindowSeconds / int64(a.ParentEvents)
	for i := range int64(a.ParentEvents) {
		at := i * stride
		if i > 0 {
			at += rng.Int64N(stride) // distinct, increasing
		}
		cs = append(cs, reduce.Change{T: uint32(a.Base + at), Prefix: parent, Set: uint32(1 + i%2), PeersSeen: 30}) //nolint:gosec // in range
	}
	slots := 1 << (a.ChildBits - parent.Bits())
	childEvents := 0
	p4 := parent.Addr().As4()
	for _, k := range rng.Perm(slots)[:a.Children] {
		b := p4
		b[1], b[2] = byte(k>>8), byte(k) //nolint:gosec // k < 2^16
		child := netip.PrefixFrom(netip.AddrFrom4(b), a.ChildBits)
		n := a.ChildAnnouncementsMin + rng.IntN(a.ChildAnnouncementsMax-a.ChildAnnouncementsMin+1)
		slot := a.WindowSeconds / int64(n)
		for j := range int64(n) {
			on := j*slot + rng.Int64N(slot-a.AnnouncementSecondsMax-1)
			off := on + 1 + rng.Int64N(a.AnnouncementSecondsMax)
			cs = append(cs,
				reduce.Change{T: uint32(a.Base + on), Prefix: child, Set: 3, PeersSeen: uint8(1 + rng.IntN(30))}, //nolint:gosec // in range
				reduce.Change{T: uint32(a.Base + off), Prefix: child, Set: 0})                                    //nolint:gosec // in range
			childEvents += 2
		}
	}
	slices.SortStableFunc(cs, func(x, y reduce.Change) int { return cmp.Compare(x.T, y.T) })
	ix, err := index.Build(a.Base, a.Base+a.WindowSeconds, cs, sets, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if err := ix.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	return ix, childEvents
}

// TestAdversarialSlash8 is blueprint §6's worst case: a /8 with 100,000
// events and 10,000 /24 children of ~10 events each. With galloping, Detect
// must finish in 2 s and take at most 2,000,000 steps (estimate: 10,000 x 10
// x log2(10^4) ~ 1.3M). The plain two-pointer walk is run too and its steps
// logged (expected ~10^9); it is skipped with a message when it takes over
// 30 s, and under the race detector.
func TestAdversarialSlash8(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "adversarial-slash8.json"))
	if err != nil {
		t.Fatal(err)
	}
	var a adversarial
	if err := json.Unmarshal(b, &a); err != nil {
		t.Fatal(err)
	}
	ix, childEvents := slash8(t, a)
	parentID := idOf(t, ix, a.Parent)
	t.Logf("parent %s: %d events; %d children: %d events (%.1f each)", a.Parent,
		ix.Off[parentID+1]-ix.Off[parentID], len(ix.Prefixes)-1, childEvents, float64(childEvents)/float64(a.Children))

	start := time.Now()
	fast, st, err := Detect(context.Background(), ix, ix.Base, ix.End, Options{})
	took := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("gallop:     %d steps, %d conflicts, %v", st.Steps, st.Conflicts, took.Round(time.Millisecond))
	if took > time.Duration(a.MaxSeconds)*time.Second {
		t.Errorf("Detect took %v, want <= %d s", took, a.MaxSeconds)
	}
	if st.Steps > a.MaxSteps {
		t.Errorf("Detect took %d steps, want <= %d", st.Steps, a.MaxSteps)
	}
	if st.Prefixes != a.Children+1 || st.Internal != 1 || st.Truncated || len(fast) == 0 {
		t.Fatalf("stats %+v", st)
	}

	t.Run("nogallop", func(t *testing.T) {
		if raceEnabled {
			t.Skip("race detector on: the ~10^9-step two-pointer run is measured without -race (go test -run TestAdversarialSlash8 -v ./internal/detect)")
		}
		limit := time.Duration(a.NoGallopTimeoutSeconds) * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		start := time.Now()
		plain, stPlain, err := Detect(ctx, ix, ix.Base, ix.End, Options{NoGallop: true})
		took := time.Since(start)
		if errors.Is(err, context.DeadlineExceeded) {
			t.Skipf("two-pointer run passed %v (stopped at %v) without finishing; its steps are not measured", limit, took.Round(time.Millisecond))
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("two-pointer: %d steps (%.2e), %d conflicts, %v; gallop takes %.4f%% of its steps",
			stPlain.Steps, float64(stPlain.Steps), stPlain.Conflicts, took.Round(time.Millisecond),
			100*float64(st.Steps)/float64(stPlain.Steps))
		if !slices.Equal(plain, fast) {
			t.Fatalf("two-pointer found %d conflicts, gallop %d: not the same", len(plain), len(fast))
		}
	})
}
