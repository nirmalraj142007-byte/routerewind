// Package segment is the on-disk form of an index: a header, a section table
// and the index's flat arrays as they lie in memory, each with a CRC-32C.
//
// Layout (little-endian, packed):
//
//	header        72 bytes
//	  magic       [4]byte "RRWD"
//	  version     uint16
//	  gen         uint64
//	  base, end   int64       window [base, end), Unix seconds
//	  p, e        uint32      prefixes, events
//	  sets        uint32      origin sets, the empty set included
//	  asns, gaps  uint32
//	  codeVersion [20]byte    git SHA, zero when unknown
//	  sections    uint16
//	section table 22 bytes per section
//	  kind        uint16
//	  offset      uint64      from the start of the file, a multiple of 8
//	  length      uint64      bytes
//	  crc32c      uint32      Castagnoli, of the section's bytes
//	sections, zero-padded to start on 8-byte boundaries
//
// The header and the table have no checksum of their own: their counts and
// lengths are checked against each other and the file size, and the SHA-256 of
// the whole file covers the rest.
package segment

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"unsafe" // the only package that uses it: array <-> bytes views

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
)

// Version is the format version written, and the only one loaded.
const Version uint16 = 1

// Limits on the counts of a header.
const (
	MaxEvents   = 1 << 31
	MaxPrefixes = 1 << 24
)

const (
	magic      = "RRWD"
	headerSize = 4 + 2 + 8 + 8 + 8 + 5*4 + 20 + 2
	entrySize  = 2 + 8 + 8 + 4
	alignment  = 8
)

// Errors of Load; Write returns ErrBounds and ErrUnsupportedEndian too.
var (
	ErrBadMagic          = errors.New("segment: bad magic")
	ErrVersion           = errors.New("segment: unsupported version")
	ErrBounds            = errors.New("segment: out of bounds")
	ErrChecksum          = errors.New("segment: checksum mismatch")
	ErrUnsupportedEndian = errors.New("segment: big-endian host not supported")
)

// Kind is what a section holds.
type Kind uint16

// Section kinds. Parent and PeersSeen are reserved: version 1 does not write
// them, and Load rejects them.
const (
	KindPrefixes Kind = iota + 1
	KindLens
	KindParent // reserved for Phase 10
	KindOff
	KindEv
	KindPeersSeen // reserved for Phase 12
	KindSetOff
	KindASNs
	KindGaps
)

func (k Kind) String() string {
	switch k {
	case KindPrefixes:
		return "prefixes"
	case KindLens:
		return "lens"
	case KindParent:
		return "parent"
	case KindOff:
		return "off"
	case KindEv:
		return "ev"
	case KindPeersSeen:
		return "peers_seen"
	case KindSetOff:
		return "setoff"
	case KindASNs:
		return "asns"
	case KindGaps:
		return "gaps"
	default:
		return fmt.Sprintf("kind(%d)", uint16(k))
	}
}

// Meta is what a segment records besides the index.
type Meta struct {
	Gen         uint64
	CodeVersion [20]byte // git SHA of the code that built it
}

// Section is one entry of the section table.
type Section struct {
	Kind   Kind
	Offset uint64
	Length uint64
	CRC    uint32
}

// numSections is the number of sections of version 1: one of each kind that
// is not reserved.
const numSections = 7

// header is the fixed part of a segment.
type header struct {
	gen                    uint64
	base, end              int64
	p, e, sets, asns, gaps uint32
	codeVersion            [20]byte
	sectionCount           uint16
}

// lengths returns the sections a segment with h's counts has, in file order,
// with their lengths. 64-bit arithmetic: no count can overflow it.
func (h *header) lengths() [numSections]Section {
	return [numSections]Section{
		{Kind: KindPrefixes, Length: uint64(h.p) * 16},
		{Kind: KindLens, Length: uint64(h.p)},
		{Kind: KindOff, Length: (uint64(h.p) + 1) * 4},
		{Kind: KindEv, Length: uint64(h.e) * 8},
		{Kind: KindSetOff, Length: (uint64(h.sets) + 1) * 4},
		{Kind: KindASNs, Length: uint64(h.asns) * 4},
		{Kind: KindGaps, Length: uint64(h.gaps) * 8},
	}
}

// checkCounts rejects counts above the maxima. sets, asns and gaps have no
// maximum of their own: the file size bounds them.
func (h *header) checkCounts() error {
	if h.p > MaxPrefixes {
		return fmt.Errorf("%w: %d prefixes, at most %d", ErrBounds, h.p, MaxPrefixes)
	}
	if h.e > MaxEvents {
		return fmt.Errorf("%w: %d events, at most %d", ErrBounds, h.e, uint32(MaxEvents))
	}
	return nil
}

func appendHeader(b []byte, h *header) []byte {
	le := binary.LittleEndian
	b = append(b, magic...)
	b = le.AppendUint16(b, Version)
	b = le.AppendUint64(b, h.gen)
	b = le.AppendUint64(b, uint64(h.base)) //nolint:gosec // bit pattern
	b = le.AppendUint64(b, uint64(h.end))  //nolint:gosec // bit pattern
	for _, v := range [...]uint32{h.p, h.e, h.sets, h.asns, h.gaps} {
		b = le.AppendUint32(b, v)
	}
	b = append(b, h.codeVersion[:]...)
	return le.AppendUint16(b, h.sectionCount)
}

// parseHeader reads the headerSize bytes of b.
func parseHeader(b []byte) (header, error) {
	le := binary.LittleEndian
	if string(b[:4]) != magic {
		return header{}, fmt.Errorf("%w: % x", ErrBadMagic, b[:4])
	}
	if v := le.Uint16(b[4:]); v != Version {
		return header{}, fmt.Errorf("%w: %d, want %d", ErrVersion, v, Version)
	}
	return header{
		gen:          le.Uint64(b[6:]),
		base:         int64(le.Uint64(b[14:])), //nolint:gosec // bit pattern
		end:          int64(le.Uint64(b[22:])), //nolint:gosec // bit pattern
		p:            le.Uint32(b[30:]),
		e:            le.Uint32(b[34:]),
		sets:         le.Uint32(b[38:]),
		asns:         le.Uint32(b[42:]),
		gaps:         le.Uint32(b[46:]),
		codeVersion:  [20]byte(b[50:70]),
		sectionCount: le.Uint16(b[70:]),
	}, nil
}

func appendEntry(b []byte, s Section) []byte {
	le := binary.LittleEndian
	b = le.AppendUint16(b, uint16(s.Kind))
	b = le.AppendUint64(b, s.Offset)
	b = le.AppendUint64(b, s.Length)
	return le.AppendUint32(b, s.CRC)
}

func parseEntry(b []byte) Section {
	le := binary.LittleEndian
	return Section{
		Kind:   Kind(le.Uint16(b)),
		Offset: le.Uint64(b[2:]),
		Length: le.Uint64(b[10:]),
		CRC:    le.Uint32(b[18:]),
	}
}

func alignUp(n uint64) uint64 { return (n + alignment - 1) &^ (alignment - 1) }

// castagnoli is only read.
var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// element is what a section's array holds: fixed-size, pointer-free and
// without padding, so that its memory on a little-endian host is its encoding.
type element interface {
	uint8 | uint32 | [16]byte | index.Event | index.Interval
}

// The sizes the encoding relies on; a mismatch does not compile.
var (
	_ [8]byte = [unsafe.Sizeof(index.Event{})]byte{}
	_ [8]byte = [unsafe.Sizeof(index.Interval{})]byte{}
)

// bytesOf returns the memory of s.
func bytesOf[T element](s []T) []byte {
	if len(s) == 0 {
		return nil
	}
	var zero T
	return unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(s))), len(s)*int(unsafe.Sizeof(zero))) //nolint:gosec // element types have no pointers or padding
}

// checkEndian fails unless the host, which reads the bytes 1, 0 as the number
// one, is little-endian.
func checkEndian(one uint16) error {
	if one != 1 {
		return ErrUnsupportedEndian
	}
	return nil
}

func hostOne() uint16 { return binary.NativeEndian.Uint16([]byte{1, 0}) }
