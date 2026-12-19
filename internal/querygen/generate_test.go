package querygen

import (
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

func buildMixTestIndex(t *testing.T) (ix *index.Index, nestedOnly []netip.Prefix, churnedOnly []netip.Prefix) {
	t.Helper()
	const base, end = 1000, 10000
	sets := [][]uint32{nil, {64496}, {64497}}

	var changes []reduce.Change
	// 1) 1,200 disjoint /24 prefixes in 10.x.y.0/24 with 1 event each (low nesting, low churn).
	// 2) 1,000 nested prefixes in 100.x.y.0/24 covered by 100.0.0.0/8 and 100.64.0.0/10 (wait: make a chain of /8, /10, /12, /16 + 1,000 /24s inside 100.64.0.0/16).
	// 3) 1,000 churned prefixes in 172.16.x.0/24 with 5 events each (nesting=1, high churn).

	// Disjoint low-churn prefixes: 10.0.0.0/24 .. 10.4.175.0/24 (1,200 prefixes).
	for i := range 1200 {
		p := netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(i >> 8), byte(i), 0}), 24)
		changes = append(changes, reduce.Change{T: base, Prefix: p, Set: 1})
	}

	// Deeply nested hierarchy under 100.64.0.0/16: /8 -> /12 -> /16 -> 1,000 /28s (nesting 4).
	for _, p := range []string{"100.0.0.0/8", "100.64.0.0/12", "100.64.0.0/16"} {
		changes = append(changes, reduce.Change{T: base, Prefix: netip.MustParsePrefix(p), Set: 1})
	}
	for i := range 1000 {
		p := netip.PrefixFrom(netip.AddrFrom4([4]byte{100, 64, byte(i >> 4), byte((i & 0xf) << 4)}), 28)
		changes = append(changes, reduce.Change{T: base, Prefix: p, Set: 1})
		nestedOnly = append(nestedOnly, p)
	}

	// Churned disjoint prefixes: 172.16.0.0/24 .. 172.19.231.0/24 (1,000 prefixes, 5 events each).
	for i := range 1000 {
		p := netip.PrefixFrom(netip.AddrFrom4([4]byte{172, 16 + byte(i>>8), byte(i), 0}), 24)
		for e := range 5 {
			set := uint32(1)
			if e%2 == 1 {
				set = 2
			}
			changes = append(changes, reduce.Change{T: uint32(base + e*10), Prefix: p, Set: set}) //nolint:gosec // small
		}
		churnedOnly = append(churnedOnly, p)
	}

	ix, err := index.Build(base, end, changes, sets, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ix, nestedOnly, churnedOnly
}

func TestGenerateDeterminismAndMix(t *testing.T) {
	ix, _, _ := buildMixTestIndex(t)

	const n = 100_000
	const seed = int64(42)
	qs := Generate(ix, seed, n)
	if len(qs) != n {
		t.Fatalf("got %d queries, want %d", len(qs), n)
	}
	again := Generate(ix, seed, n)
	if !slices.Equal(qs, again) {
		t.Fatal("same seed produced different queries")
	}
	other := Generate(ix, seed+1, n)
	if slices.Equal(qs, other) {
		t.Fatal("different seed produced identical queries")
	}

	// Check time bounds and bucket proportions.
	// Note the three blocks in buildMixTestIndex are disjoint:
	//   10.0.0.0/8   = 1,200 / 3,203 of announced (~37.46%)
	//   100.0.0.0/8  = 1,003 / 3,203 of announced (~31.31%) + ALL 20% nested bucket
	//   172.16.0.0/12 = 1,000 / 3,203 of announced (~31.22%) + ALL 10% churned bucket
	// Expected share of each block under 70/20/10:
	//   10.x:    0.70 * (1200/3203)          = 26.23%
	//   100.x:   0.70 * (1003/3203) + 0.20   = 41.92%
	//   172.16+: 0.70 * (1000/3203) + 0.10   = 31.86%
	var in10, in100, in172 int
	p10 := netip.MustParsePrefix("10.0.0.0/8")
	p100 := netip.MustParsePrefix("100.0.0.0/8")
	p172 := netip.MustParsePrefix("172.16.0.0/12")
	for i, q := range qs {
		if q.T < ix.Base || q.T >= ix.End {
			t.Fatalf("query %d time %d outside [%d, %d)", i, q.T, ix.Base, ix.End)
		}
		switch {
		case p10.Contains(q.IP):
			in10++
		case p100.Contains(q.IP):
			in100++
		case p172.Contains(q.IP):
			in172++
		default:
			t.Fatalf("query %d IP %v outside all announced prefixes", i, q.IP)
		}
	}
	checkShare := func(name string, got int, wantFrac float64) {
		t.Helper()
		frac := float64(got) / float64(n)
		diff := frac - wantFrac
		if diff < 0 {
			diff = -diff
		}
		if diff > 0.02 {
			t.Errorf("%s share = %.4f (%d/%d), want %.4f ± 0.02", name, frac, got, n, wantFrac)
		}
	}
	checkShare("uniform-only (10.x)", in10, 0.70*(1200.0/3203.0))
	checkShare("nested (100.x)", in100, 0.70*(1003.0/3203.0)+0.20)
	checkShare("churned (172.16+)", in172, 0.70*(1000.0/3203.0)+0.10)
}

// GenerateLabelled returns Generate's queries exactly, and each label is the
// component the query was drawn from.
func TestGenerateLabelled(t *testing.T) {
	ix, _, _ := buildMixTestIndex(t)
	const n = 50_000
	qs, comp := GenerateLabelled(ix, 42, n)
	if !slices.Equal(qs, Generate(ix, 42, n)) || len(comp) != n {
		t.Fatal("GenerateLabelled's queries differ from Generate's")
	}
	var count [3]int
	p100 := netip.MustParsePrefix("100.0.0.0/8")
	p172 := netip.MustParsePrefix("172.16.0.0/12")
	for i, c := range comp {
		count[c]++
		// The nested bucket lies in 100.0.0.0/8 and the churned one in
		// 172.16.0.0/12 (buildMixTestIndex).
		if c == Nested && !p100.Contains(qs[i].IP) || c == Churned && !p172.Contains(qs[i].IP) {
			t.Fatalf("query %d (%s) labelled %s", i, qs[i].IP, c)
		}
	}
	for c, want := range []float64{0.7, 0.2, 0.1} {
		if got := float64(count[c]) / n; got < want-0.01 || got > want+0.01 {
			t.Errorf("%s share %.4f, want %.2f ± 0.01", Component(c), got, want)
		}
	}
}

func TestGenerateEdgeCases(t *testing.T) {
	if got := Generate(nil, 1, 10); got != nil {
		t.Errorf("nil index: got %v", got)
	}
	empty, err := index.Build(100, 200, nil, [][]uint32{nil}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := Generate(empty, 1, 10); got != nil {
		t.Errorf("empty index: got %v", got)
	}
	// Withdrawal-only prefix is not announced, so Generate returns nil.
	unannounced, err := index.Build(100, 200, []reduce.Change{{T: 100, Prefix: netip.MustParsePrefix("10.0.0.0/8"), Set: 0}}, [][]uint32{nil}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := Generate(unannounced, 1, 10); got != nil {
		t.Errorf("unannounced-only index: got %v", got)
	}
	ix, _, _ := buildMixTestIndex(t)
	if got := Generate(ix, 1, 0); got != nil {
		t.Errorf("n=0: got %v", got)
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	ix, _, _ := buildMixTestIndex(t)
	const seed = int64(-123456789)
	qs := Generate(ix, seed, 500)
	// Include IPv6, IPv4-mapped IPv6, and invalid address edge cases.
	qs[0].IP = netip.MustParseAddr("2001:db8::1")
	qs[1].IP = netip.MustParseAddr("::ffff:192.0.2.1")
	qs[2].IP = netip.Addr{}

	path := filepath.Join(t.TempDir(), "sub", "queries.bin")
	if err := Save(path, qs, seed); err != nil {
		t.Fatal(err)
	}
	got, gotSeed, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if gotSeed != seed {
		t.Errorf("seed = %d, want %d", gotSeed, seed)
	}
	if !slices.Equal(got, qs) {
		t.Errorf("loaded queries differ from saved queries")
	}

	// Corrupt magic / truncated file should error.
	b, err := os.ReadFile(path) //nolint:gosec // test file in TempDir
	if err != nil {
		t.Fatal(err)
	}
	badMagic := filepath.Join(t.TempDir(), "badmagic.bin")
	bm := slices.Clone(b)
	bm[0] = 'X'
	if err := os.WriteFile(badMagic, bm, 0o600); err != nil { //nolint:gosec // test file in TempDir
		t.Fatal(err)
	}
	if _, _, err := Load(badMagic); err == nil {
		t.Error("expected error on bad magic")
	}

	trunc := filepath.Join(t.TempDir(), "trunc.bin")
	if err := os.WriteFile(trunc, b[:len(b)-1], 0o600); err != nil { //nolint:gosec // test file in TempDir
		t.Fatal(err)
	}
	if _, _, err := Load(trunc); err == nil {
		t.Error("expected error on truncated file")
	}
}

func TestGenerateMisses(t *testing.T) {
	ix, _, _ := buildMixTestIndex(t)
	const n = 10_000
	qs := GenerateMisses(ix, 42, n)
	if len(qs) != n {
		t.Fatalf("got %d queries, want %d", len(qs), n)
	}
	if !slices.Equal(qs, GenerateMisses(ix, 42, n)) {
		t.Fatal("same seed produced different queries")
	}
	head := Generate(ix, 42, n)
	misses := 0
	for i, q := range qs {
		r, err := ix.Lookup(q.IP, q.T)
		if err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 && q != head[i] {
			t.Fatalf("query %d is not the headline mix's", i)
		}
		if i%2 == 1 && !r.Found {
			misses++
		}
	}
	if misses != n/2 {
		t.Errorf("%d misses, want %d", misses, n/2)
	}
}
