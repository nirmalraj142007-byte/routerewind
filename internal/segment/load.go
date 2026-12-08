package segment

import (
	"context"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"time"

	"github.com/gaissmai/bart"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
)

// LoadStats says where the time of a Load went.
type LoadStats struct {
	Read     time.Duration // header, table and sections, allocation included
	CRC      time.Duration
	LPM      time.Duration // rebuilding the prefix table
	Forest   time.Duration // checking the parent section, or rebuilding it (version 1)
	Validate time.Duration
	Bytes    int64 // read from the source
}

// Load reads the segment of size bytes that src holds. The header and the
// section table are checked against each other and size before anything whose
// size they give is allocated; then each section is read straight into the
// array it becomes. The index owns its memory: src is not used after Load.
//
// The checks of the contents are minimal: the checksums, Off, that every
// prefix is one, and the forest: a version-2 segment's parent section must give
// each prefix -1 or an earlier id that strictly covers it; a version-1 segment
// has none, and the forest is rebuilt (index.BuildForest).
func Load(ctx context.Context, src io.ReaderAt, size int64) (*index.Index, LoadStats, error) {
	var st LoadStats
	ix, err := load(ctx, src, size, &st)
	return ix, st, err
}

func load(ctx context.Context, src io.ReaderAt, size int64, st *LoadStats) (*index.Index, error) {
	if err := checkEndian(hostOne()); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("segment: load: %w", err)
	}
	began := time.Now()
	h, table, err := readTable(src, size, st)
	st.Read += time.Since(began)
	if err != nil {
		return nil, err
	}

	ix := &index.Index{Gen: h.gen, Base: h.base, End: h.end}
	r := sectionReader{ctx: ctx, src: src, st: st, table: table[:h.sections()]}
	ix.Prefixes = readSection[[16]byte](&r, KindPrefixes, uint64(h.p))
	ix.Lens = readSection[uint8](&r, KindLens, uint64(h.p))
	if h.version != version1 {
		ix.Parent = readSection[int32](&r, KindParent, uint64(h.p))
	}
	ix.Off = readSection[uint32](&r, KindOff, uint64(h.p)+1)
	ix.Ev = readSection[index.Event](&r, KindEv, uint64(h.e))
	ix.SetOff = readSection[uint32](&r, KindSetOff, uint64(h.sets)+1)
	ix.ASNs = readSection[uint32](&r, KindASNs, uint64(h.asns))
	ix.Gaps = readSection[index.Interval](&r, KindGaps, uint64(h.gaps))
	if r.err != nil {
		return nil, r.err
	}

	began = time.Now()
	ix.LPM = new(bart.Table[uint32])
	for id := range h.p {
		if id&0xffff == 0 {
			if err := ctx.Err(); err != nil {
				return nil, fmt.Errorf("segment: load: %w", err)
			}
		}
		p := ix.Prefix(id)
		if !p.IsValid() { // a length that its family does not have
			return nil, fmt.Errorf("%w: prefix %d has length byte %#x", ErrBounds, id, ix.Lens[id])
		}
		ix.LPM.Insert(p, id)
	}
	st.LPM = time.Since(began)

	began = time.Now()
	if h.version == version1 {
		ix.BuildForest()
	} else {
		err = ix.CheckForest()
	}
	st.Forest = time.Since(began)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBounds, err)
	}

	began = time.Now()
	err = checkOff(ix.Off, len(ix.Ev))
	st.Validate = time.Since(began)
	if err != nil {
		return nil, err
	}
	return ix, nil
}

// Sections reads and checks the header and the section table of the segment of
// size bytes that src holds, and returns the table in the format's order.
func Sections(src io.ReaderAt, size int64) ([]Section, error) {
	h, table, err := readTable(src, size, new(LoadStats))
	if err != nil {
		return nil, err
	}
	return table[:h.sections()], nil
}

// readTable reads and checks the header and the section table. It allocates
// the same few hundred bytes whatever they say.
func readTable(src io.ReaderAt, size int64, st *LoadStats) (header, [numSections]Section, error) {
	var table [numSections]Section
	buf := make([]byte, headerSize+numSections*entrySize)
	if size < headerSize {
		return header{}, table, fmt.Errorf("%w: %d bytes, the header alone has %d", ErrBounds, size, headerSize)
	}
	if err := readFull(src, buf[:headerSize], 0, st); err != nil {
		return header{}, table, fmt.Errorf("segment: read header: %w", err)
	}
	h, err := parseHeader(buf)
	if err != nil {
		return header{}, table, err
	}
	if err := h.checkCounts(); err != nil {
		return header{}, table, err
	}
	n := h.sections()
	if int(h.sectionCount) != n {
		return header{}, table, fmt.Errorf("%w: %d sections, version %d has %d", ErrBounds, h.sectionCount, h.version, n)
	}
	tableEnd := int64(headerSize + n*entrySize)
	buf = buf[:tableEnd]
	if size < tableEnd {
		return header{}, table, fmt.Errorf("%w: %d bytes, header and section table have %d", ErrBounds, size, tableEnd)
	}
	if err := readFull(src, buf[headerSize:], headerSize, st); err != nil {
		return header{}, table, fmt.Errorf("segment: read section table: %w", err)
	}
	table = h.lengths()
	if err := placeSections(buf[headerSize:], table[:n], tableEnd, size); err != nil {
		return header{}, table, err
	}
	return h, table, nil
}

// placeSections parses the section table entries and fills in the offsets and
// checksums of table, which holds the kinds and the lengths that the counts
// give. The entries may come in any order: each kind once, with its length.
// Equal numbers of both, so none is missing. Each section must be aligned,
// after the table (which ends at tableEnd), inside the size bytes of the file,
// and overlap no other.
func placeSections(entries []byte, table []Section, tableEnd, size int64) error {
	var seen [16]bool
	n := len(table)
	if n > len(seen) || len(entries) < n*entrySize { // not reached: callers pass their own fixed tables
		return fmt.Errorf("%w: section table", ErrBounds)
	}
	for i := range n {
		s := parseEntry(entries[i*entrySize:])
		at := 0
		for at < n && (table[at].Kind != s.Kind || seen[at]) {
			at++
		}
		if at >= n {
			return fmt.Errorf("%w: unexpected section %v", ErrBounds, s.Kind)
		}
		if want := table[at].Length; s.Length != want {
			return fmt.Errorf("%w: section %v has %d bytes, its count needs %d", ErrBounds, s.Kind, s.Length, want)
		}
		total := uint64(size)                                                                                                                  //nolint:gosec // not negative, checked by the callers
		if s.Offset%alignment != 0 || s.Offset < uint64(tableEnd) || s.Offset > total || s.Length > total-s.Offset || s.Length > math.MaxInt { //nolint:gosec // tableEnd > 0
			return fmt.Errorf("%w: section %v at offset %d with %d bytes, in a file of %d", ErrBounds, s.Kind, s.Offset, s.Length, size)
		}
		for j, o := range table {
			if seen[j] && s.Offset < o.Offset+o.Length && o.Offset < s.Offset+s.Length {
				return fmt.Errorf("%w: sections %v and %v overlap", ErrBounds, o.Kind, s.Kind)
			}
		}
		table[at], seen[at] = s, true
	}
	return nil
}

// sectionReader reads sections until the first error, which it keeps.
type sectionReader struct {
	ctx   context.Context //nolint:containedctx // lives as long as the Load call
	src   io.ReaderAt
	st    *LoadStats
	table []Section
	err   error
}

// readSection allocates the count elements of a section and reads them in
// place. readTable has checked the section's length against count and the file
// size.
func readSection[T element](r *sectionReader, kind Kind, count uint64) []T {
	if r.err != nil {
		return nil
	}
	if err := r.ctx.Err(); err != nil {
		r.err = fmt.Errorf("segment: load: %w", err)
		return nil
	}
	var s Section
	for i := range r.table {
		if r.table[i].Kind == kind {
			s = r.table[i]
		}
	}
	began := time.Now()
	out := make([]T, count)
	view := bytesOf(out)
	if uint64(len(view)) != s.Length { // not reached: readTable compared them
		r.err = fmt.Errorf("%w: section %v", ErrBounds, kind)
		return nil
	}
	err := readFull(r.src, view, int64(s.Offset), r.st) //nolint:gosec // inside the file
	r.st.Read += time.Since(began)
	if err != nil {
		r.err = fmt.Errorf("segment: read section %v: %w", kind, err)
		return nil
	}
	began = time.Now()
	sum := crc32.Checksum(view, castagnoli)
	r.st.CRC += time.Since(began)
	if sum != s.CRC {
		r.err = fmt.Errorf("%w: section %v: crc32c %08x, want %08x", ErrChecksum, kind, sum, s.CRC)
		return nil
	}
	return out
}

// readFull fills b from offset off of src. A source that ends early is an
// error even when it does not say so.
func readFull(src io.ReaderAt, b []byte, off int64, st *LoadStats) error {
	if len(b) == 0 {
		return nil
	}
	n, err := src.ReadAt(b, off)
	st.Bytes += int64(n)
	if n == len(b) {
		return nil // a ReaderAt may return io.EOF with the last byte
	}
	if err == nil || err == io.EOF { //nolint:errorlint // ReaderAt returns io.EOF itself
		return io.ErrUnexpectedEOF
	}
	return err
}

// checkOff checks that Off cuts the events into P runs.
func checkOff(off []uint32, events int) error {
	if off[0] != 0 {
		return fmt.Errorf("%w: off starts at %d", ErrBounds, off[0])
	}
	for i := 1; i < len(off); i++ {
		if off[i] < off[i-1] {
			return fmt.Errorf("%w: off decreases at %d", ErrBounds, i)
		}
	}
	if last := off[len(off)-1]; uint64(last) != uint64(events) { //nolint:gosec // a length
		return fmt.Errorf("%w: off ends at %d, there are %d events", ErrBounds, last, events)
	}
	return nil
}
