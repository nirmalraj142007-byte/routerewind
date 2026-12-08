package segment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"hash/crc32"
	"io"
	"net/netip"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/gaissmai/bart"
	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// TestMain makes 1,000 cases the default of the property tests here; a
// -rapid.checks on the command line, parsed later, still wins.
func TestMain(m *testing.M) {
	if err := flag.Set("rapid.checks", "1000"); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

const base, end = 1000, 2000

var meta = Meta{Gen: 7, CodeVersion: [20]byte{0xde, 0xad, 19: 0xbe}}

// tiny has both families and no empty section: Gaps, which Build leaves
// empty, is filled in.
func tiny(t testing.TB) *index.Index {
	t.Helper()
	p4, p6 := netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("2001:db8::1/128")
	ix, err := index.Build(base, end, []reduce.Change{
		{T: 1010, Prefix: p4, Set: 1},
		{T: 1020, Prefix: p6, Set: 3},
		{T: 1030, Prefix: p4, Set: 0},
	}, indextest.Sets())
	if err != nil {
		t.Fatal(err)
	}
	ix.Gaps = []index.Interval{{Start: 5, End: 9}}
	return ix
}

func mustWrite(t testing.TB, ix *index.Index) []byte {
	t.Helper()
	var buf bytes.Buffer
	sum, size, err := Write(&buf, ix, meta)
	if err != nil {
		t.Fatal(err)
	}
	if size != int64(buf.Len()) || sum != sha256.Sum256(buf.Bytes()) {
		t.Fatalf("Write returned size %d, sum %x for %d bytes", size, sum, buf.Len())
	}
	return buf.Bytes()
}

func loadBytes(b []byte) (*index.Index, LoadStats, error) {
	return Load(context.Background(), bytes.NewReader(b), int64(len(b)))
}

// parseTable parses the section table without checking it: as many entries as
// the version in the header has, version 2's when it is not 1.
func parseTable(b []byte) []Section {
	n := numSections
	if binary.LittleEndian.Uint16(b[4:]) == version1 {
		n = numSectionsV1
	}
	out := make([]Section, n)
	for i := range out {
		out[i] = parseEntry(b[headerSize+i*entrySize:])
	}
	return out
}

// The exact bytes of the fixed part: the format must not change under the same
// version.
func TestFormat(t *testing.T) {
	b := mustWrite(t, tiny(t))
	le := binary.LittleEndian
	want := []byte("RRWD")
	want = le.AppendUint16(want, 2)
	want = le.AppendUint64(want, 7)
	want = le.AppendUint64(want, base)
	want = le.AppendUint64(want, end)
	for _, n := range []uint32{2, 3, 5, 7, 1} { // p, e, sets, asns, gaps
		want = le.AppendUint32(want, n)
	}
	want = append(want, meta.CodeVersion[:]...)
	want = le.AppendUint16(want, 8)
	if len(want) != 72 {
		t.Fatalf("header has %d bytes", len(want))
	}
	// {kind, offset, length}: 72 + 8*22 = 248, the first section's offset.
	var order []Section
	for _, s := range [][3]uint64{{1, 248, 32}, {2, 280, 2}, {3, 288, 8}, {4, 296, 12}, {5, 312, 24}, {7, 336, 24}, {8, 360, 28}, {9, 392, 8}} {
		order = append(order, Section{Kind: Kind(s[0]), Offset: s[1], Length: s[2]}) //nolint:gosec // small
	}
	for i, s := range order {
		sec := b[s.Offset : s.Offset+s.Length]
		order[i].CRC = crc32.Checksum(sec, crc32.MakeTable(crc32.Castagnoli))
		want = le.AppendUint16(want, uint16(s.Kind))
		want = le.AppendUint64(want, s.Offset)
		want = le.AppendUint64(want, s.Length)
		want = le.AppendUint32(want, order[i].CRC)
	}
	if !bytes.Equal(b[:len(want)], want) {
		t.Errorf("header and table\n% x\nwant\n% x", b[:len(want)], want)
	}
	if len(b) != 400 {
		t.Errorf("%d bytes, want 400", len(b))
	}
	if got := b[288:296]; !bytes.Equal(got, []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}) {
		t.Errorf("parent is % x, want two roots", got)
	}
	if got := b[312:336]; !bytes.Equal(got, []byte{10, 0, 0, 0, 1, 0, 0, 0, 30, 0, 0, 0, 0, 0, 0, 0, 20, 0, 0, 0, 3, 0, 0, 0}) {
		t.Errorf("ev is % x", got)
	}
	got, err := Sections(bytes.NewReader(b), int64(len(b)))
	if err != nil || !reflect.DeepEqual(got, order) {
		t.Errorf("Sections = %v, %v, want %v", got, err, order)
	}
}

func TestProp_RoundTrip(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		c := indextest.Cases().Draw(rt, "case")
		ix, err := index.Build(c.Base, c.End, c.Changes, c.Sets)
		if err != nil {
			rt.Fatal(err)
		}
		if rapid.Bool().Draw(rt, "gaps") {
			ix.Gaps = []index.Interval{{Start: 0, End: 1}, {Start: 3, End: 5}}
		}
		var buf bytes.Buffer
		if _, _, err := Write(&buf, ix, meta); err != nil {
			rt.Fatal(err)
		}

		got, st, err := loadBytes(buf.Bytes())
		if err != nil {
			rt.Fatal(err)
		}
		if got.SHA256() != ix.SHA256() || !slices.Equal(got.Parent, ix.Parent) {
			rt.Fatal("SHA256 or Parent differs after a round trip")
		}
		if got.Gen != meta.Gen || got.LPM.Size() != len(ix.Prefixes) {
			rt.Fatalf("gen %d, %d prefixes in LPM, want %d and %d", got.Gen, got.LPM.Size(), meta.Gen, len(ix.Prefixes))
		}
		if st.Bytes <= 0 || st.Bytes > int64(buf.Len()) {
			rt.Fatalf("%d bytes read of %d", st.Bytes, buf.Len())
		}
		for _, q := range indextest.Queries(c).Draw(rt, "queries") {
			want, wantErr := ix.Lookup(q.IP, q.T)
			r, err := got.Lookup(q.IP, q.T)
			if !reflect.DeepEqual(r, want) || !errors.Is(err, wantErr) {
				rt.Fatalf("%v at %d: %+v, %v, want %+v, %v", q.IP, q.T, r, err, want, wantErr)
			}
		}
		var again bytes.Buffer
		if _, _, err := Write(&again, got, meta); err != nil {
			rt.Fatal(err)
		}
		if !bytes.Equal(again.Bytes(), buf.Bytes()) {
			rt.Fatal("writing what was loaded gives other bytes")
		}
	})
}

// Any bit of any section: ErrChecksum, naming the section.
func TestCorruptSection(t *testing.T) {
	good := mustWrite(t, tiny(t))
	for _, s := range parseTable(good) {
		t.Run(s.Kind.String(), func(t *testing.T) {
			for bit := range s.Length * 8 {
				b := bytes.Clone(good)
				b[s.Offset+bit/8] ^= 1 << (bit % 8)
				ix, _, err := loadBytes(b)
				if ix != nil || !errors.Is(err, ErrChecksum) || !strings.Contains(err.Error(), "section "+s.Kind.String()+":") {
					t.Fatalf("bit %d: %v, want ErrChecksum naming %v", bit, err, s.Kind)
				}
			}
		})
	}
}

// Every shorter length, both with the true size and with a source that ends
// before the size it was said to have.
func TestTruncated(t *testing.T) {
	good := mustWrite(t, tiny(t))
	for n := range good {
		if ix, _, err := loadBytes(good[:n]); ix != nil || !errors.Is(err, ErrBounds) {
			t.Errorf("%d bytes: %v, want ErrBounds", n, err)
		}
		if ix, _, err := Load(context.Background(), bytes.NewReader(good[:n]), int64(len(good))); ix != nil || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("%d of %d bytes: %v, want ErrUnexpectedEOF", n, len(good), err)
		}
	}
}

func TestProp_TruncatedNeverPanics(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		c := indextest.Cases().Draw(rt, "case")
		ix, err := index.Build(c.Base, c.End, c.Changes, c.Sets)
		if err != nil {
			rt.Fatal(err)
		}
		var buf bytes.Buffer
		if _, _, err := Write(&buf, ix, meta); err != nil {
			rt.Fatal(err)
		}
		// The last section may be empty; then the file may end early and
		// still be whole. Cut inside what the sections need.
		var need uint64
		for _, s := range parseTable(buf.Bytes()) {
			if s.Length > 0 {
				need = max(need, s.Offset+s.Length)
			}
		}
		n := rapid.Uint64Range(0, need-1).Draw(rt, "n")
		if _, _, err := loadBytes(buf.Bytes()[:n]); err == nil {
			rt.Fatalf("no error for %d of %d bytes", n, need)
		}
	})
}

// put16, put32 and put64 return a copy of b with one field replaced.
func put16(b []byte, at int, v uint16) []byte {
	b = bytes.Clone(b)
	binary.LittleEndian.PutUint16(b[at:], v)
	return b
}

func put32(b []byte, at int, v uint32) []byte {
	b = bytes.Clone(b)
	binary.LittleEndian.PutUint32(b[at:], v)
	return b
}

func put64(b []byte, at int, v uint64) []byte {
	b = bytes.Clone(b)
	binary.LittleEndian.PutUint64(b[at:], v)
	return b
}

// Field offsets.
const (
	atP = 30
	atE = 34
)

func atOffset(section int) int { return headerSize + section*entrySize + 2 }
func atLength(section int) int { return headerSize + section*entrySize + 10 }

func TestHostileHeader(t *testing.T) {
	const prefixes, lens, parent, off, ev = 0, 1, 2, 3, 4 // indexes in the section table
	good := mustWrite(t, tiny(t))
	cases := map[string][]byte{}
	// A whole header and table, with lengths that agree with the count, so
	// that only the size gives it away.
	for _, p := range []uint32{MaxPrefixes - 1, MaxPrefixes, MaxPrefixes + 1, 1<<32 - 1} {
		b := put32(good, atP, p)
		b = put64(b, atLength(prefixes), uint64(p)*16)
		b = put64(b, atLength(lens), uint64(p))
		b = put64(b, atLength(parent), uint64(p)*4)
		b = put64(b, atLength(off), (uint64(p)+1)*4)
		cases[fmt.Sprintf("p=%d", p)] = b
	}
	for _, e := range []uint32{MaxEvents - 1, MaxEvents, MaxEvents + 1, 1<<32 - 1} {
		cases[fmt.Sprintf("e=%d", e)] = put64(put32(good, atE, e), atLength(ev), uint64(e)*8)
		cases[fmt.Sprintf("e=%d, old length", e)] = put32(good, atE, e)
	}
	// 2^40 does not fit the counts; the lengths and offsets have the room.
	for _, v := range []uint64{1 << 40, 1 << 43, 1 << 63, 1<<64 - 8} {
		cases[fmt.Sprintf("ev length=%d", v)] = put64(good, atLength(ev), v)
		cases[fmt.Sprintf("ev offset=%d", v)] = put64(good, atOffset(ev), v)
	}
	for at, name := range map[int]string{38: "sets", 42: "asns", 46: "gaps"} {
		cases[name+"=2^32-1"] = put32(good, at, 1<<32-1)
	}
	for name, b := range cases {
		for _, size := range []int{100, len(b)} {
			t.Run(fmt.Sprintf("%s/size=%d", name, size), func(t *testing.T) {
				b := b[:size]
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				ix, _, err := loadBytes(b)
				runtime.ReadMemStats(&after)
				if ix != nil || !errors.Is(err, ErrBounds) {
					t.Errorf("err = %v, want ErrBounds", err)
				}
				if got := after.TotalAlloc - before.TotalAlloc; got >= 1<<20 {
					t.Errorf("allocated %d bytes, want < 1 MiB", got)
				}
			})
		}
	}
}

// refreshCRC recomputes the checksums of the sections that lie inside b, so
// that changed contents get past them.
func refreshCRC(b []byte) {
	for i, s := range parseTable(b) {
		if s.Offset <= uint64(len(b)) && s.Length <= uint64(len(b))-s.Offset {
			binary.LittleEndian.PutUint32(b[headerSize+i*entrySize+18:], crc32.Checksum(b[s.Offset:s.Offset+s.Length], castagnoli))
		}
	}
}

func TestLoadErrors(t *testing.T) {
	good := mustWrite(t, tiny(t))
	tab := parseTable(good)
	edit := func(f func(b []byte)) []byte {
		b := bytes.Clone(good)
		f(b)
		refreshCRC(b)
		return b
	}
	for _, tc := range []struct {
		name string
		b    []byte
		want error
	}{
		{"empty", nil, ErrBounds},
		{"magic", edit(func(b []byte) { b[0] = 'X' }), ErrBadMagic},
		{"version 0", edit(func(b []byte) { b[4] = 0 }), ErrVersion},
		{"version 3", edit(func(b []byte) { b[4] = 3 }), ErrVersion},
		{"version 1 with 8 sections", put16(good, 4, 1), ErrBounds},
		{"too few sections", edit(func(b []byte) { b[70] = 7 }), ErrBounds},
		{"too many sections", edit(func(b []byte) { b[70], b[71] = 0xff, 0xff }), ErrBounds},
		{"unknown kind", edit(func(b []byte) { b[headerSize] = 99 }), ErrBounds},
		{"reserved kind", edit(func(b []byte) { b[headerSize] = byte(KindPeersSeen) }), ErrBounds},
		{"no parent, gaps twice", edit(func(b []byte) { b[headerSize+2*entrySize] = byte(KindGaps) }), ErrBounds},
		{"a kind twice", edit(func(b []byte) { b[headerSize] = byte(KindOff) }), ErrBounds},
		{"unaligned", put64(good, atOffset(7), tab[7].Offset-4), ErrBounds},
		{"inside the header", put64(good, atOffset(0), 0), ErrBounds},
		{"overlap", put64(good, atOffset(7), tab[6].Offset), ErrBounds},
		{"one byte short", put64(good, atLength(1), tab[1].Length-1), ErrBounds},
		{"off starts above 0", edit(func(b []byte) { b[tab[3].Offset] = 1 }), ErrBounds},
		{"off decreases", edit(func(b []byte) { b[tab[3].Offset+4] = 4 }), ErrBounds},
		{"off ends early", edit(func(b []byte) { b[tab[3].Offset+8] = 2 }), ErrBounds},
		{"parent is a later id", edit(func(b []byte) { binary.LittleEndian.PutUint32(b[tab[2].Offset:], 1) }), index.ErrForest},
		{"parent is itself", edit(func(b []byte) { binary.LittleEndian.PutUint32(b[tab[2].Offset+4:], 1) }), index.ErrForest},
		{"parent below -1", edit(func(b []byte) { binary.LittleEndian.PutUint32(b[tab[2].Offset+4:], 0xfffffffe) }), index.ErrForest},
		{"parent of the other family", edit(func(b []byte) { binary.LittleEndian.PutUint32(b[tab[2].Offset+4:], 0) }), index.ErrForest},
		{"IPv4 length 33", edit(func(b []byte) { b[tab[1].Offset] = 33 }), ErrBounds},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if ix, _, err := loadBytes(tc.b); ix != nil || !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
	if _, _, err := Load(context.Background(), bytes.NewReader(good), -1); !errors.Is(err, ErrBounds) {
		t.Errorf("negative size: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := Load(ctx, bytes.NewReader(good), int64(len(good))); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	fail := errors.New("no more")
	if _, _, err := Load(context.Background(), failAt{bytes.NewReader(good), 300, fail}, int64(len(good))); !errors.Is(err, fail) {
		t.Errorf("failing source: %v", err)
	}
}

// failAt fails reads that reach offset at.
type failAt struct {
	r   *bytes.Reader
	at  int64
	err error
}

func (f failAt) ReadAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > f.at {
		return 0, f.err
	}
	return f.r.ReadAt(p, off)
}

// The table may list the sections in any order.
func TestSectionOrder(t *testing.T) {
	want := tiny(t)
	b := mustWrite(t, want)
	entries := b[headerSize : headerSize+numSections*entrySize]
	rev := make([]byte, 0, len(entries))
	for i := numSections - 1; i >= 0; i-- {
		rev = append(rev, entries[i*entrySize:(i+1)*entrySize]...)
	}
	copy(entries, rev)
	ix, _, err := loadBytes(b)
	if err != nil {
		t.Fatal(err)
	}
	if ix.SHA256() != want.SHA256() {
		t.Error("another index")
	}
}

func TestWriteErrors(t *testing.T) {
	for name, mutate := range map[string]func(*index.Index){
		"no off":    func(ix *index.Index) { ix.Off = nil },
		"lens":      func(ix *index.Index) { ix.Lens = ix.Lens[1:] },
		"no setoff": func(ix *index.Index) { ix.SetOff = nil },
	} {
		ix := tiny(t)
		mutate(ix)
		if _, _, err := Write(io.Discard, ix, meta); !errors.Is(err, ErrBounds) {
			t.Errorf("%s: %v, want ErrBounds", name, err)
		}
	}
	// A writer that stops anywhere is an error, and size is what it took.
	good := mustWrite(t, tiny(t))
	for n := range good {
		w := &shortWriter{room: n}
		if _, size, err := Write(w, tiny(t), meta); !errors.Is(err, errFull) || size != int64(n) {
			t.Fatalf("writer of %d bytes: size %d, %v", n, size, err)
		}
	}
}

var errFull = errors.New("full")

type shortWriter struct{ room int }

func (w *shortWriter) Write(p []byte) (int, error) {
	if len(p) > w.room {
		n := w.room
		w.room = 0
		return n, errFull
	}
	w.room -= len(p)
	return len(p), nil
}

func TestEndian(t *testing.T) {
	if err := checkEndian(binary.BigEndian.Uint16([]byte{1, 0})); !errors.Is(err, ErrUnsupportedEndian) {
		t.Errorf("big-endian: %v", err)
	}
	if err := checkEndian(binary.LittleEndian.Uint16([]byte{1, 0})); err != nil {
		t.Errorf("little-endian: %v", err)
	}
}

// Load makes one allocation per section, of the section's size, and no copy of
// the file. The expected count for tiny, whose 8 sections are all non-empty:
//
//	8  the section arrays
//	1  the buffer for the header and section table (248 bytes)
//	1  the index.Index
//	2  the LoadStats and the parsed section table, small and of fixed size
//	n  the LPM rebuild, measured here by doing just that
//
// Each array must be as long as its capacity: exact, never grown.
func TestZeroCopyAllocs(t *testing.T) {
	b := mustWrite(t, tiny(t))
	src := bytes.NewReader(b)
	ctx := context.Background()
	var ix *index.Index
	got := testing.AllocsPerRun(200, func() {
		var err error
		if ix, _, err = Load(ctx, src, int64(len(b))); err != nil {
			t.Fatal(err)
		}
	})
	var lpm *bart.Table[uint32]
	n := testing.AllocsPerRun(200, func() {
		lpm = new(bart.Table[uint32])
		for id := range uint32(len(ix.Prefixes)) { //nolint:gosec // small
			lpm.Insert(ix.Prefix(id), id)
		}
	})
	const sections, other = numSections, 4
	if got != sections+other+n {
		t.Errorf("%v allocations, want %d sections + %d of fixed size + %v for the LPM", got, sections, other, n)
	}
	if lpm.Size() != ix.LPM.Size() {
		t.Error("another LPM")
	}
	for i, c := range []struct{ length, capacity, size int }{
		{len(ix.Prefixes), cap(ix.Prefixes), 16}, {len(ix.Lens), cap(ix.Lens), 1}, {len(ix.Parent), cap(ix.Parent), 4},
		{len(ix.Off), cap(ix.Off), 4}, {len(ix.Ev), cap(ix.Ev), 8},
		{len(ix.SetOff), cap(ix.SetOff), 4}, {len(ix.ASNs), cap(ix.ASNs), 4}, {len(ix.Gaps), cap(ix.Gaps), 8},
	} {
		s := parseTable(b)[i]
		if c.length == 0 || c.length != c.capacity || uint64(c.length*c.size) != s.Length { //nolint:gosec // small
			t.Errorf("%v: %d elements, capacity %d, section has %d bytes", s.Kind, c.length, c.capacity, s.Length)
		}
	}
}

// With 16 MB of events, all Load allocates is little more than the sections: a
// copy of the file, or of the largest section, would double it.
func TestZeroCopyBytes(t *testing.T) {
	ix := tiny(t)
	ix.Ev = make([]index.Event, 2_000_000)
	ix.Off = []uint32{0, 1, uint32(len(ix.Ev))} //nolint:gosec // 2,000,000
	b := mustWrite(t, ix)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, st, err := loadBytes(b)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	if got, limit := after.TotalAlloc-before.TotalAlloc, uint64(len(b))+1<<20; got > limit {
		t.Errorf("allocated %d bytes for a segment of %d", got, len(b))
	}
	if pad := int64(len(b)) - st.Bytes; pad < 0 || pad >= numSections*alignment {
		t.Errorf("%d bytes read of %d", st.Bytes, len(b))
	}
}

// A version-1 segment (no parent section, Phases 7 to 9) still loads: the
// forest is rebuilt, and the index is the one that was written.
func TestLoadVersion1(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		c := indextest.Cases().Draw(rt, "case")
		ix, err := index.Build(c.Base, c.End, c.Changes, c.Sets)
		if err != nil {
			rt.Fatal(err)
		}
		var buf bytes.Buffer
		if _, _, err := write(&buf, ix, meta, version1); err != nil {
			rt.Fatal(err)
		}
		b := buf.Bytes()
		if binary.LittleEndian.Uint16(b[4:]) != 1 || binary.LittleEndian.Uint16(b[70:]) != numSectionsV1 {
			rt.Fatal("not a version-1 header")
		}
		secs, err := Sections(bytes.NewReader(b), int64(len(b)))
		if err != nil || len(secs) != numSectionsV1 || slices.ContainsFunc(secs, func(s Section) bool { return s.Kind == KindParent }) {
			rt.Fatalf("sections %v, %v", secs, err)
		}
		got, _, err := loadBytes(b)
		if err != nil {
			rt.Fatal(err)
		}
		if got.SHA256() != ix.SHA256() || !slices.Equal(got.Parent, ix.Parent) {
			rt.Fatal("another index, or another forest")
		}
		for _, q := range indextest.Queries(c).Draw(rt, "queries") {
			want, wantErr := ix.Lookup(q.IP, q.T)
			r, err := got.Lookup(q.IP, q.T)
			if !reflect.DeepEqual(r, want) || !errors.Is(err, wantErr) {
				rt.Fatalf("%v at %d: %+v, %v, want %+v, %v", q.IP, q.T, r, err, want, wantErr)
			}
		}
	})
}

// The fixed part of version 1 is as Phases 7 to 9 wrote it.
func TestFormatVersion1(t *testing.T) {
	var buf bytes.Buffer
	if _, _, err := write(&buf, tiny(t), meta, version1); err != nil {
		t.Fatal(err)
	}
	b := buf.Bytes()
	want := [][3]uint64{{1, 232, 32}, {2, 264, 2}, {4, 272, 12}, {5, 288, 24}, {7, 312, 24}, {8, 336, 28}, {9, 368, 8}}
	if len(b) != 376 || binary.LittleEndian.Uint16(b[70:]) != 7 {
		t.Fatalf("%d bytes, %d sections", len(b), binary.LittleEndian.Uint16(b[70:]))
	}
	for i, w := range want {
		s := parseEntry(b[headerSize+i*entrySize:])
		if uint64(s.Kind) != w[0] || s.Offset != w[1] || s.Length != w[2] {
			t.Errorf("section %d: %+v, want %v", i, s, w)
		}
	}
}

func TestWriteNoForest(t *testing.T) {
	ix := tiny(t)
	ix.Parent = nil
	if _, _, err := Write(io.Discard, ix, meta); !errors.Is(err, ErrBounds) {
		t.Errorf("no Parent: %v, want ErrBounds", err)
	}
}
