package segment

import (
	"crypto/sha256"
	"fmt"
	"hash/crc32"
	"io"
	"math"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
)

// Write writes ix as a segment and returns the SHA-256 and the size of what it
// wrote. The bytes depend on ix and m alone; Gen is m's, not ix's.
func Write(w io.Writer, ix *index.Index, m Meta) (sum [32]byte, size int64, err error) {
	if err := checkEndian(hostOne()); err != nil {
		return sum, 0, err
	}
	h, err := headerOf(ix, m)
	if err != nil {
		return sum, 0, err
	}

	// The arrays in the order of lengths.
	data := [numSections][]byte{
		bytesOf(ix.Prefixes), bytesOf(ix.Lens), bytesOf(ix.Off), bytesOf(ix.Ev),
		bytesOf(ix.SetOff), bytesOf(ix.ASNs), bytesOf(ix.Gaps),
	}
	table := h.lengths()
	at := uint64(headerSize + numSections*entrySize)
	for i := range table {
		at = alignUp(at)
		table[i].Offset = at
		table[i].CRC = crc32.Checksum(data[i], castagnoli)
		at += table[i].Length
	}

	head := appendHeader(make([]byte, 0, headerSize+numSections*entrySize), &h)
	for _, s := range table {
		head = appendEntry(head, s)
	}
	hash := sha256.New()
	out := io.MultiWriter(w, hash)
	put := func(b []byte) error {
		n, err := out.Write(b)
		size += int64(n)
		return err
	}
	if err := put(head); err != nil {
		return sum, size, fmt.Errorf("segment: write header: %w", err)
	}
	var pad [alignment]byte
	for i, s := range table {
		if err := put(pad[:s.Offset-uint64(size)]); err != nil { //nolint:gosec // size <= s.Offset < size+8
			return sum, size, fmt.Errorf("segment: write padding: %w", err)
		}
		if err := put(data[i]); err != nil {
			return sum, size, fmt.Errorf("segment: write section %v: %w", s.Kind, err)
		}
	}
	return [32]byte(hash.Sum(nil)), size, nil
}

// headerOf returns the header of ix, checking that the lengths of its arrays
// agree and fit.
func headerOf(ix *index.Index, m Meta) (header, error) {
	for _, n := range [...]int{len(ix.Prefixes), len(ix.Ev), len(ix.SetOff), len(ix.ASNs), len(ix.Gaps)} {
		if uint64(n) > math.MaxUint32 { //nolint:gosec // a length
			return header{}, fmt.Errorf("%w: array of %d", ErrBounds, n)
		}
	}
	if len(ix.Lens) != len(ix.Prefixes) || len(ix.Off) != len(ix.Prefixes)+1 || len(ix.SetOff) == 0 {
		return header{}, fmt.Errorf("%w: %d prefixes, %d lens, %d off, %d setoff",
			ErrBounds, len(ix.Prefixes), len(ix.Lens), len(ix.Off), len(ix.SetOff))
	}
	h := header{
		gen: m.Gen, base: ix.Base, end: ix.End,
		p:            uint32(len(ix.Prefixes)),   //nolint:gosec // checked above
		e:            uint32(len(ix.Ev)),         //nolint:gosec // checked above
		sets:         uint32(len(ix.SetOff) - 1), //nolint:gosec // checked above
		asns:         uint32(len(ix.ASNs)),       //nolint:gosec // checked above
		gaps:         uint32(len(ix.Gaps)),       //nolint:gosec // checked above
		codeVersion:  m.CodeVersion,
		sectionCount: numSections,
	}
	return h, h.checkCounts()
}
