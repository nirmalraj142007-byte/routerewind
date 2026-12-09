package segment

import (
	"crypto/sha256"
	"fmt"
	"hash/crc32"
	"io"
	"math"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
)

// Write writes ix as a segment of the current Version and returns the SHA-256
// and the size of what it wrote. The bytes depend on ix and m alone; Gen is
// m's, not ix's. ix.Parent must be its forest (index.BuildForest).
func Write(w io.Writer, ix *index.Index, m Meta) (sum [32]byte, size int64, err error) {
	return write(w, ix, m, Version)
}

// write writes ix in the given format version; tests write version 1.
func write(w io.Writer, ix *index.Index, m Meta, version uint16) (sum [32]byte, size int64, err error) {
	if err := checkEndian(hostOne()); err != nil {
		return sum, 0, err
	}
	h, err := headerOf(ix, m, version)
	if err != nil {
		return sum, 0, err
	}

	// The arrays in the order of lengths.
	data := [numSections][]byte{
		bytesOf(ix.Prefixes), bytesOf(ix.Lens), bytesOf(ix.Parent), bytesOf(ix.Off), bytesOf(ix.Ev),
		bytesOf(ix.PeersSeen), bytesOf(ix.SetOff), bytesOf(ix.ASNs), bytesOf(ix.Gaps),
	}
	switch version {
	case version2:
		data = [numSections][]byte{
			bytesOf(ix.Prefixes), bytesOf(ix.Lens), bytesOf(ix.Parent), bytesOf(ix.Off), bytesOf(ix.Ev),
			bytesOf(ix.SetOff), bytesOf(ix.ASNs), bytesOf(ix.Gaps),
		}
	case version1:
		data = [numSections][]byte{
			bytesOf(ix.Prefixes), bytesOf(ix.Lens), bytesOf(ix.Off), bytesOf(ix.Ev),
			bytesOf(ix.SetOff), bytesOf(ix.ASNs), bytesOf(ix.Gaps),
		}
	}
	n := h.sections()
	table := h.lengths()
	return writeFile(w, appendHeader(make([]byte, 0, headerSize+n*entrySize), &h), table[:n], data[:n])
}

// writeFile writes head (a header), the section table and the sections, each
// aligned, and returns the SHA-256 and the size of what it wrote. table holds
// the kinds and lengths of data, in file order; writeFile fills in the offsets
// and checksums.
func writeFile(w io.Writer, head []byte, table []Section, data [][]byte) (sum [32]byte, size int64, err error) {
	at := uint64(len(head) + len(table)*entrySize)
	for i := range table {
		at = alignUp(at)
		table[i].Offset = at
		table[i].CRC = crc32.Checksum(data[i], castagnoli)
		at += table[i].Length
	}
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
		if uint64(len(data[i])) != s.Length { // not reached: the callers derive both from the same counts
			return sum, size, fmt.Errorf("%w: section %v has %d bytes, its count needs %d", ErrBounds, s.Kind, len(data[i]), s.Length)
		}
		if err := put(data[i]); err != nil {
			return sum, size, fmt.Errorf("segment: write section %v: %w", s.Kind, err)
		}
	}
	return [32]byte(hash.Sum(nil)), size, nil
}

// headerOf returns the header of ix in the given version, checking that the
// lengths of its arrays agree and fit.
func headerOf(ix *index.Index, m Meta, version uint16) (header, error) {
	for _, n := range [...]int{len(ix.Prefixes), len(ix.Ev), len(ix.SetOff), len(ix.ASNs), len(ix.Gaps)} {
		if uint64(n) > math.MaxUint32 { //nolint:gosec // a length
			return header{}, fmt.Errorf("%w: array of %d", ErrBounds, n)
		}
	}
	if len(ix.Lens) != len(ix.Prefixes) || len(ix.Off) != len(ix.Prefixes)+1 || len(ix.SetOff) == 0 {
		return header{}, fmt.Errorf("%w: %d prefixes, %d lens, %d off, %d setoff",
			ErrBounds, len(ix.Prefixes), len(ix.Lens), len(ix.Off), len(ix.SetOff))
	}
	if version != version1 && len(ix.Parent) != len(ix.Prefixes) {
		return header{}, fmt.Errorf("%w: %d prefixes, %d parents", ErrBounds, len(ix.Prefixes), len(ix.Parent))
	}
	if version == Version && len(ix.PeersSeen) != len(ix.Ev) {
		return header{}, fmt.Errorf("%w: %d events, %d peers_seen", ErrBounds, len(ix.Ev), len(ix.PeersSeen))
	}
	h := header{
		version: version,
		gen:     m.Gen, base: ix.Base, end: ix.End,
		p:           uint32(len(ix.Prefixes)),   //nolint:gosec // checked above
		e:           uint32(len(ix.Ev)),         //nolint:gosec // checked above
		sets:        uint32(len(ix.SetOff) - 1), //nolint:gosec // checked above
		asns:        uint32(len(ix.ASNs)),       //nolint:gosec // checked above
		gaps:        uint32(len(ix.Gaps)),       //nolint:gosec // checked above
		codeVersion: m.CodeVersion,
	}
	h.sectionCount = uint16(h.sections()) //nolint:gosec // 9 at most
	return h, h.checkCounts()
}
