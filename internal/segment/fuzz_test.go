package segment

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/netip"
	"runtime"
	"slices"
	"testing"

	"github.com/gaissmai/bart"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// maxFuzzInput bounds fuzz inputs: with it Load allocates at most the input's
// size in arrays plus bart's nodes for a few thousand prefixes, well inside
// the budget.
const (
	maxFuzzInput = 64 << 10
	maxFuzzAlloc = 64 << 20
)

// FuzzLoad loads the input as it is and, because few mutations survive a
// CRC-32C, again with the checksums made right. Whatever Load returns passes
// index.Validate (R13), and its allocations stay bounded (R15).
func FuzzLoad(f *testing.F) {
	good := mustWrite(f, tiny(f))
	f.Add(good)
	f.Add(mustWrite(f, fuzzIndex(f)))
	for _, v := range []uint16{version1, version2} {
		var old bytes.Buffer
		if _, _, err := write(&old, tiny(f), meta, v); err != nil {
			f.Fatal(err)
		}
		f.Add(old.Bytes())
	}
	for _, n := range []int{0, 3, headerSize - 1, headerSize, 100, headerSize + numSections*entrySize, len(good) / 2, len(good) - 1} {
		f.Add(good[:n])
	}
	for _, at := range []int{0, 4, atP, atE, 40, 70, atOffset(0), atLength(0), atOffset(3), atLength(3), 240, 264, 272, 290, 320, 340, 370} {
		b := bytes.Clone(good)
		b[at] ^= 0x81
		f.Add(b)
	}
	f.Add(put32(good, atE, MaxEvents))
	f.Add(put32(good, atP, MaxPrefixes))
	f.Add(put32(good, 38, MaxSets+1))
	f.Add(put32(good, 46, 1<<21))
	f.Add(put64(good, atLength(3), 1<<40))
	f.Add(append(bytes.Clone(good), "trailing"...))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxFuzzInput {
			t.Skip()
		}
		fuzzLoad(t, data)
		if len(data) >= headerSize+numSections*entrySize {
			data = bytes.Clone(data)
			refreshCRC(data)
			fuzzLoad(t, data)
		}
	})
}

func fuzzLoad(t *testing.T, data []byte) {
	t.Helper()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	ix, st, err := Load(context.Background(), bytes.NewReader(data), int64(len(data)))
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > maxFuzzAlloc {
		t.Fatalf("allocated %d bytes for %d", got, len(data))
	}
	if st.Bytes > int64(len(data)) {
		t.Fatalf("read %d bytes of %d", st.Bytes, len(data))
	}
	if err != nil {
		if ix != nil {
			t.Fatalf("an index and %v", err)
		}
		return
	}
	// What loads is valid, writes, and loads again the same.
	if err := ix.Validate(); err != nil {
		t.Fatalf("Load returned an index that fails Validate: %v", err)
	}
	if ix.LPM.Size() != len(ix.Prefixes) {
		t.Fatalf("%d prefixes in the LPM, %d in the index", ix.LPM.Size(), len(ix.Prefixes))
	}
	var buf bytes.Buffer
	m := Meta{Gen: binary.LittleEndian.Uint64(data[6:]), CodeVersion: [20]byte(data[50:70])}
	if _, _, err := Write(&buf, ix, m); err != nil {
		t.Fatalf("write what was loaded: %v", err)
	}
	again, _, err := loadBytes(buf.Bytes())
	if err != nil {
		t.Fatalf("load what was written: %v", err)
	}
	if again.SHA256() != ix.SHA256() || again.Gen != ix.Gen || !slices.Equal(again.Parent, ix.Parent) {
		t.Fatal("another index after a round trip")
	}
}

// fuzzIndex is a valid index with nesting in both families, peers seen and
// gaps: the seed of FuzzValidate.
func fuzzIndex(t testing.TB) *index.Index {
	t.Helper()
	p := netip.MustParsePrefix
	ix, err := index.Build(base, end, []reduce.Change{
		{T: 1000, Prefix: p("10.0.0.0/8"), Set: 1, PeersSeen: 17},
		{T: 1000, Prefix: p("2001:db8::/32"), Set: 2, PeersSeen: 3},
		{T: 1010, Prefix: p("10.1.0.0/16"), Set: 2, PeersSeen: 4},
		{T: 1020, Prefix: p("10.1.2.0/24"), Set: 4, PeersSeen: 1},
		{T: 1030, Prefix: p("10.1.0.0/16"), Set: 0},
		{T: 1040, Prefix: p("10.0.0.0/8"), Set: 3, PeersSeen: 9},
		{T: 1050, Prefix: p("2001:db8:1::/48"), Set: 1, PeersSeen: 2},
		{T: 1060, Prefix: p("10.1.2.0/24"), Set: 0},
		{T: 1070, Prefix: p("10.1.0.0/16"), Set: 1, PeersSeen: 6},
		{T: 1080, Prefix: p("2001:db8::/32"), Set: 0},
	}, testSets(), []index.Interval{{Start: 1015, End: 1025}, {Start: 1500, End: 1600}})
	if err != nil {
		t.Fatal(err)
	}
	return ix
}

func testSets() [][]uint32 {
	return [][]uint32{nil, {64496}, {64497}, {64496, 64497}, {64497, 64498, 4200000000}}
}

// fuzzQueries is the fixed query set of FuzzValidate: addresses inside, at
// the edges of and next to the seed's prefixes, at the event times, the
// seconds around them and the window's edges.
func fuzzQueries() (ips []netip.Addr, times []int64) {
	for _, s := range []string{
		"10.0.0.0", "10.255.255.255", "10.1.0.1", "10.1.2.3", "10.1.2.255", "10.1.3.0", "10.2.0.0", "11.0.0.0",
		"9.255.255.255", "2001:db8::1", "2001:db8:1::1", "2001:db8:2::", "2001:db9::", "::ffff:10.1.2.3", "0.0.0.0",
	} {
		ips = append(ips, netip.MustParseAddr(s))
	}
	times = []int64{1000, 1001, 1009, 1010, 1019, 1020, 1021, 1030, 1045, 1059, 1060, 1075, 1080, 1550, 1999}
	return ips, times
}

// FuzzValidate damages one byte of one array of a loaded, valid index. Then
// either Validate rejects it, or the index (its LPM rebuilt, as Load would)
// answers every query of a fixed set as the oracle does over the intervals
// that the damaged arrays describe: Validate's invariants are enough for
// Lookup to be right, and Lookup never panics on what passes them.
func FuzzValidate(f *testing.F) {
	seed := mustWrite(f, fuzzIndex(f))
	for which := range uint8(9) {
		f.Add(which, uint32(0), byte(1))
		f.Add(which, uint32(5), byte(0x80))
		f.Add(which, uint32(13), byte(0xff))
	}
	ips, times := fuzzQueries()
	f.Fuzz(func(t *testing.T, which uint8, at uint32, xor byte) {
		ix, _, err := loadBytes(seed)
		if err != nil {
			t.Fatal(err)
		}
		arrays := [...][]byte{
			bytesOf(ix.Prefixes), bytesOf(ix.Lens), bytesOf(ix.Parent), bytesOf(ix.Off), bytesOf(ix.Ev),
			bytesOf(ix.PeersSeen), bytesOf(ix.SetOff), bytesOf(ix.ASNs), bytesOf(ix.Gaps),
		}
		b := arrays[int(which)%len(arrays)]
		b[int(at%uint32(len(b)))] ^= xor //nolint:gosec // every array of the seed is non-empty
		if err := ix.Validate(); err != nil {
			return
		}
		ix.LPM = new(bart.Table[uint32])
		for id := range uint32(len(ix.Prefixes)) { //nolint:gosec // small
			ix.LPM.Insert(ix.Prefix(id), id)
		}
		// The oracle's input: every event of the damaged arrays.
		var changes []reduce.Change
		for id := range len(ix.Prefixes) {
			for k := ix.Off[id]; k < ix.Off[id+1]; k++ {
				e := ix.Ev[k]
				changes = append(changes, reduce.Change{
					T: uint32(ix.Base) + e.T, Prefix: ix.Prefix(uint32(id)), Set: e.Set, PeersSeen: ix.PeersSeen[k], //nolint:gosec // small
				})
			}
		}
		iv := oracle.FromChanges(ix.End, changes)
		for _, ip := range ips {
			for _, at := range times {
				got, err := ix.Lookup(ip, at)
				if err != nil {
					t.Fatalf("%v at %d: %v", ip, at, err)
				}
				want := oracle.Lookup(iv, oracle.Query{IP: ip, T: at})
				lo, hi := ix.SetOff[want.Set], ix.SetOff[want.Set+1]
				if got.Found != want.Found || got.Prefix != want.Prefix || got.Since != want.Since || got.Until != want.End ||
					got.PeersSeen != want.PeersSeen || !slices.Equal(got.Origins, ix.ASNs[lo:hi]) {
					t.Fatalf("%v at %d: index %+v, oracle %+v", ip, at, got, want)
				}
				rel := uint32(at - ix.Base) //nolint:gosec // inside the window
				inGap := slices.ContainsFunc(ix.Gaps, func(g index.Interval) bool { return g.Start <= rel && rel < g.End })
				if got.Gap != inGap {
					t.Fatalf("%v at %d: gap %v, want %v (gaps %v)", ip, at, got.Gap, inGap, ix.Gaps)
				}
			}
		}
	})
}
