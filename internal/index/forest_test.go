package index

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"slices"
	"testing"

	"pgregory.net/rapid"
)

// fromPrefixes is an index with these prefixes (sorted here) and no events:
// enough for the forest.
func fromPrefixes(ps []netip.Prefix) *Index {
	ps = slices.Clone(ps)
	slices.SortFunc(ps, comparePrefix)
	ix := &Index{Prefixes: make([][16]byte, len(ps)), Lens: make([]uint8, len(ps))}
	for id, p := range ps {
		copy(ix.Prefixes[id][:], p.Addr().AsSlice())
		ix.Lens[id] = encodeLen(p)
	}
	ix.BuildForest()
	return ix
}

// nestedPrefixes draws up to 5,000 distinct prefixes of both families. Most
// extend an earlier prefix by a few bits, so chains run deep (up to the 129
// IPv6 lengths); some are new roots anywhere.
func nestedPrefixes() *rapid.Generator[[]netip.Prefix] {
	return rapid.Custom(func(t *rapid.T) []netip.Prefix {
		n := rapid.IntRange(1, 5000).Draw(t, "n")
		seen := make(map[netip.Prefix]bool, n)
		out := make([]netip.Prefix, 0, n)
		add := func(p netip.Prefix) {
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
		randomPrefix := func() netip.Prefix {
			var a [16]byte
			binary.BigEndian.PutUint64(a[:8], rapid.Uint64().Draw(t, "addr"))
			binary.BigEndian.PutUint64(a[8:], rapid.Uint64().Draw(t, "addr"))
			if rapid.Bool().Draw(t, "v6") {
				return netip.PrefixFrom(netip.AddrFrom16(a), rapid.IntRange(0, 128).Draw(t, "bits6")).Masked()
			}
			return netip.PrefixFrom(netip.AddrFrom4([4]byte(a[:4])), rapid.IntRange(0, 32).Draw(t, "bits4")).Masked()
		}
		for len(out) < n {
			if len(out) == 0 || rapid.IntRange(0, 9).Draw(t, "root") == 0 {
				add(randomPrefix())
				continue
			}
			parent := out[rapid.IntRange(0, len(out)-1).Draw(t, "parent")]
			free := parent.Addr().BitLen() - parent.Bits()
			if free == 0 {
				continue
			}
			ext := rapid.IntRange(1, min(free, 8)).Draw(t, "extend")
			add(extend(parent, ext, rapid.IntRange(0, 1<<ext-1).Draw(t, "bits")))
		}
		return out
	})
}

// extend returns the prefix ext bits longer than p whose new bits are v.
func extend(p netip.Prefix, ext, v int) netip.Prefix {
	a := p.Addr().AsSlice()
	for i := range ext {
		if v>>(ext-1-i)&1 == 1 {
			bit := p.Bits() + i
			a[bit/8] |= 0x80 >> (bit % 8)
		}
	}
	addr, _ := netip.AddrFromSlice(a)
	return netip.PrefixFrom(addr, p.Bits()+ext)
}

// bruteParents is the longest strict cover of each prefix, by comparing every
// pair: O(P^2), and independent of covers and the sort. Each prefix is a
// 128-bit number (IPv4 in the top 32 bits) and a family, so that the inner
// loop is a few integer operations.
func bruteParents(ps []netip.Prefix) []int32 {
	type num struct {
		hi, lo uint64
		bits   int
		v4     bool
	}
	ns := make([]num, len(ps))
	for i, p := range ps {
		a := p.Addr().As16()
		if p.Addr().Is4() {
			a = [16]byte{}
			copy(a[:], p.Addr().AsSlice())
		}
		ns[i] = num{binary.BigEndian.Uint64(a[:8]), binary.BigEndian.Uint64(a[8:]), p.Bits(), p.Addr().Is4()}
	}
	// mask returns the top bits bits of a 128-bit number.
	mask := func(bits int) (hi, lo uint64) {
		switch {
		case bits == 0:
			return 0, 0
		case bits <= 64:
			return ^uint64(0) << (64 - bits), 0
		default:
			return ^uint64(0), ^uint64(0) << (128 - bits)
		}
	}
	out := make([]int32, len(ps))
	for i, p := range ns {
		best, bestBits := int32(-1), -1
		for j, q := range ns {
			if q.v4 != p.v4 || q.bits >= p.bits || q.bits <= bestBits {
				continue
			}
			mh, ml := mask(q.bits)
			if p.hi&mh == q.hi && p.lo&ml == q.lo {
				best, bestBits = int32(j), q.bits //nolint:gosec // at most 5,000
			}
		}
		out[i] = best
	}
	return out
}

func TestProp_ForestMatchesBrute(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		ix := fromPrefixes(nestedPrefixes().Draw(rt, "prefixes"))
		ps := make([]netip.Prefix, len(ix.Prefixes))
		for id := range ps {
			ps[id] = ix.Prefix(uint32(id)) //nolint:gosec // at most 5,000
		}
		want := bruteParents(ps)
		for i, p := range ix.Parent {
			if p >= int32(i) { //nolint:gosec // at most 5,000
				rt.Fatalf("Parent[%d] = %d, not below %d", i, p, i)
			}
			if p != want[i] {
				rt.Fatalf("Parent[%d] (%v) = %d, brute force says %d", i, ps[i], p, want[i])
			}
		}
		if err := ix.CheckForest(); err != nil {
			rt.Fatal(err)
		}
		v4, v6 := ix.Depth()
		if v4 > 33 || v6 > 129 || v4 < 0 || v6 < 0 {
			rt.Fatalf("depth %d (IPv4), %d (IPv6)", v4, v6)
		}
	})
}

// The deepest chains each family has: every length, all nested.
func TestForestFullChains(t *testing.T) {
	var ps []netip.Prefix
	for bits := range 33 {
		ps = append(ps, netip.PrefixFrom(netip.MustParseAddr("255.255.255.255"), bits).Masked())
	}
	for bits := range 129 {
		ps = append(ps, netip.PrefixFrom(netip.MustParseAddr("8000::1"), bits).Masked())
	}
	ix := fromPrefixes(ps)
	if v4, v6 := ix.Depth(); v4 != 33 || v6 != 129 {
		t.Errorf("depth %d, %d, want 33, 129", v4, v6)
	}
	if !slices.Equal(ix.Parent, bruteParents(ps)) {
		t.Errorf("Parent = %v", ix.Parent)
	}
}

func TestForestTwoNested(t *testing.T) {
	ix := mustBuild(t, base, end, twoNested(), testSets)
	if want := []int32{-1, 0}; !slices.Equal(ix.Parent, want) {
		t.Errorf("Parent = %v, want %v", ix.Parent, want)
	}
	// The default routes of the two families do not cover each other, and
	// IPv6 /128 (stored as lenV6Host) is covered by its /127.
	ix = fromPrefixes([]netip.Prefix{pfx("0.0.0.0/0"), pfx("::/0"), pfx("::/127"), pfx("::/128"), pfx("::1/128")})
	if want := []int32{-1, -1, 1, 2, 2}; !slices.Equal(ix.Parent, want) {
		t.Errorf("Parent = %v, want %v", ix.Parent, want)
	}
}

func TestCheckForest(t *testing.T) {
	for name, mutate := range map[string]func(*Index){
		"later id":      func(ix *Index) { ix.Parent[0] = 1 },
		"itself":        func(ix *Index) { ix.Parent[1] = 1 },
		"below -1":      func(ix *Index) { ix.Parent[1] = -2 },
		"not a cover":   func(ix *Index) { ix.Parent[2] = 0 },
		"too short":     func(ix *Index) { ix.Parent = ix.Parent[:1] },
		"sibling cover": func(ix *Index) { ix.Parent[2] = 1 },
	} {
		ix := fromPrefixes([]netip.Prefix{pfx("10.0.0.0/8"), pfx("10.0.0.0/16"), pfx("11.0.0.0/8")})
		if err := ix.CheckForest(); err != nil {
			t.Fatal(err)
		}
		mutate(ix)
		if err := ix.CheckForest(); !errors.Is(err, ErrForest) {
			t.Errorf("%s: %v, want ErrForest", name, err)
		}
	}
}

// Lookup makes no allocation on any path: a hit on the longest prefix, a hit
// after walking to the parent, a miss after walking the whole chain, an
// address no prefix covers, and the errors.
func TestLookupAllocs(t *testing.T) {
	ix := validSmall(t) // with gaps and PeersSeen
	in, out := netip.MustParseAddr("10.1.2.3"), netip.MustParseAddr("11.0.0.1")
	mapped := netip.MustParseAddr("::ffff:10.1.2.3")
	var sink int
	got := testing.AllocsPerRun(1000, func() {
		for _, q := range []struct {
			ip netip.Addr
			t  int64
		}{{in, 1035}, {in, 1042}, {in, 1005}, {out, 1035}, {mapped, 1035}, {in, 1150}, {out, 1550}, {in, end}, {netip.Addr{}, base}} {
			r, _ := ix.Lookup(q.ip, q.t)
			sink += len(r.Origins) + int(r.PeersSeen)
		}
	})
	if got != 0 {
		t.Errorf("Lookup allocates %v times per run, want 0", got)
	}
	_ = sink
}
