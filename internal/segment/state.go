package segment

// The reducer state object (DDR-9, R10): a reduce.State in a flat file with a
// header, a section table and one CRC-32C per section, like a segment.
//
// Layout (little-endian, packed):
//
//	header        40 bytes
//	  magic       [4]byte "RRST"
//	  version     uint16      2
//	  gen         uint64      the generation the state belongs to
//	  peers       uint32
//	  prefixes    uint32
//	  sets        uint32      the empty set included
//	  asns        uint32
//	  cursorLen   uint32      bytes of the cursor's file name
//	  pending     uint32      pending Changes
//	  sections    uint16      10
//	section table 22 bytes per section, as in a segment
//	sections, zero-padded to start on 8-byte boundaries
//	  peers       24 bytes per peer: address [16]byte (IPv4 in the first 4),
//	              ASN uint32, family uint8 (4, 6, or 0 for no address), 3 zero bytes
//	  peer_up     1 byte per peer, 0 or 1
//	  prefixes    18 bytes per prefix in reducer id order: address [16]byte,
//	              family uint8 (4 or 6), length uint8
//	  origin      uint32 per (peer, prefix), row-major: peer 0's row first
//	  cur_set     uint32 per prefix
//	  cur_peers   uint8 per prefix
//	  set_off     uint32 per set, plus one: set s is set_asns[set_off[s]:set_off[s+1]]
//	  set_asns    uint32 per ASN
//	  cursor      time int64, then the file name (cursorLen bytes)
//	  pending     16 bytes per pending Change, in order: T uint32, prefix
//	              (reducer id) uint32, set uint32, peers_seen uint8, 3 zero bytes
//
// Version 2 added pending: Changes stamped at or after the published window's
// end, which the next generation indexes (version 1 is not loaded).
//
// LoadState checks the file: checksums, lengths against the header and the
// size before anything is allocated, canonical prefixes and addresses, peer_up
// values, set_off. reduce.Restore checks the state itself.

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net/netip"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// StateVersion is the state format version written, and the only one loaded.
const StateVersion uint16 = 2

// MaxCursorFile bounds the cursor's file name.
const MaxCursorFile = 4096

// MaxPending bounds the pending Changes: those of the records that run past
// a window's end, a few seconds of one file.
const MaxPending = 1 << 24

const (
	stateMagic      = "RRST"
	stateHeaderSize = 4 + 2 + 8 + 6*4 + 2
	stateSections   = 10
	pendingRecord   = 16
	peerRecord      = 24
	prefixRecord    = 18
)

type stateHeader struct {
	gen                                             uint64
	peers, prefixes, sets, asns, cursorLen, pending uint32
	sectionCount                                    uint16
}

// lengths returns the sections of a state with h's counts, in file order.
func (h *stateHeader) lengths() [stateSections]Section {
	p, n := uint64(h.peers), uint64(h.prefixes)
	return [stateSections]Section{
		{Kind: KindStatePeers, Length: p * peerRecord},
		{Kind: KindStatePeerUp, Length: p},
		{Kind: KindStatePrefixes, Length: n * prefixRecord},
		{Kind: KindStateOrigin, Length: p * n * 4},
		{Kind: KindStateCurSet, Length: n * 4},
		{Kind: KindStateCurPeers, Length: n},
		{Kind: KindStateSetOff, Length: (uint64(h.sets) + 1) * 4},
		{Kind: KindStateSetASNs, Length: uint64(h.asns) * 4},
		{Kind: KindStateCursor, Length: 8 + uint64(h.cursorLen)},
		{Kind: KindStatePending, Length: uint64(h.pending) * pendingRecord},
	}
}

func (h *stateHeader) checkCounts() error {
	switch {
	case h.peers > reduce.MaxPeers:
		return fmt.Errorf("%w: %d peers, at most %d", ErrBounds, h.peers, reduce.MaxPeers)
	case h.prefixes > MaxPrefixes:
		return fmt.Errorf("%w: %d prefixes, at most %d", ErrBounds, h.prefixes, MaxPrefixes)
	case h.sets == 0 || h.sets == math.MaxUint32:
		return fmt.Errorf("%w: %d sets", ErrBounds, h.sets)
	case h.cursorLen > MaxCursorFile:
		return fmt.Errorf("%w: cursor file name of %d bytes, at most %d", ErrBounds, h.cursorLen, MaxCursorFile)
	case h.pending > MaxPending:
		return fmt.Errorf("%w: %d pending changes, at most %d", ErrBounds, h.pending, MaxPending)
	}
	return nil
}

func appendStateHeader(b []byte, h *stateHeader) []byte {
	le := binary.LittleEndian
	b = append(b, stateMagic...)
	b = le.AppendUint16(b, StateVersion)
	b = le.AppendUint64(b, h.gen)
	for _, v := range [...]uint32{h.peers, h.prefixes, h.sets, h.asns, h.cursorLen, h.pending} {
		b = le.AppendUint32(b, v)
	}
	return le.AppendUint16(b, h.sectionCount)
}

func parseStateHeader(b []byte) (stateHeader, error) {
	le := binary.LittleEndian
	if string(b[:4]) != stateMagic {
		return stateHeader{}, fmt.Errorf("%w: % x", ErrBadMagic, b[:4])
	}
	if v := le.Uint16(b[4:]); v != StateVersion {
		return stateHeader{}, fmt.Errorf("%w: state version %d, want %d", ErrVersion, v, StateVersion)
	}
	return stateHeader{
		gen:          le.Uint64(b[6:]),
		peers:        le.Uint32(b[14:]),
		prefixes:     le.Uint32(b[18:]),
		sets:         le.Uint32(b[22:]),
		asns:         le.Uint32(b[26:]),
		cursorLen:    le.Uint32(b[30:]),
		pending:      le.Uint32(b[34:]),
		sectionCount: le.Uint16(b[38:]),
	}, nil
}

// WriteState writes st as the state of generation gen and returns the SHA-256
// and the size of what it wrote. The bytes depend on st and gen alone.
func WriteState(w io.Writer, st *reduce.State, gen uint64) (sum [32]byte, size int64, err error) {
	if err := checkEndian(hostOne()); err != nil {
		return sum, 0, err
	}
	np, n := len(st.Peers), len(st.Prefixes)
	switch {
	case len(st.PeerUp) != np || len(st.Origin) != np || len(st.CurSet) != n || len(st.CurPeers) != n:
		return sum, 0, fmt.Errorf("%w: %d peers, %d peer_up, %d origin rows; %d prefixes, %d cur_set, %d cur_peers",
			ErrBounds, np, len(st.PeerUp), len(st.Origin), n, len(st.CurSet), len(st.CurPeers))
	case len(st.Sets) == 0 || uint64(len(st.Sets)) >= math.MaxUint32: //nolint:gosec // a length
		return sum, 0, fmt.Errorf("%w: %d sets", ErrBounds, len(st.Sets))
	case uint64(n) > MaxPrefixes || np > reduce.MaxPeers || len(st.CursorFile) > MaxCursorFile || len(st.Pending) > MaxPending:
		return sum, 0, fmt.Errorf("%w: %d prefixes, %d peers, cursor file name of %d bytes", ErrBounds, n, np, len(st.CursorFile))
	}
	h := stateHeader{
		gen:          gen,
		peers:        uint32(np),                 //nolint:gosec // checked above
		prefixes:     uint32(n),                  //nolint:gosec // checked above
		sets:         uint32(len(st.Sets)),       //nolint:gosec // checked above
		cursorLen:    uint32(len(st.CursorFile)), //nolint:gosec // checked above
		pending:      uint32(len(st.Pending)),    //nolint:gosec // checked above
		sectionCount: stateSections,
	}

	peers := make([]byte, 0, np*peerRecord)
	for _, p := range st.Peers {
		if p.Addr.Zone() != "" {
			return sum, 0, fmt.Errorf("%w: peer %v has a zone", ErrBounds, p.Addr)
		}
		var a [16]byte
		var fam uint8
		switch {
		case p.Addr.Is4():
			a4 := p.Addr.As4()
			copy(a[:], a4[:])
			fam = 4
		case p.Addr.Is6():
			a = p.Addr.As16()
			fam = 6
		}
		peers = append(peers, a[:]...)
		peers = binary.LittleEndian.AppendUint32(peers, p.ASN)
		peers = append(peers, fam, 0, 0, 0)
	}
	up := make([]byte, np)
	for i, u := range st.PeerUp {
		if u {
			up[i] = 1
		}
	}
	prefixes := make([]byte, 0, n*prefixRecord)
	for id, p := range st.Prefixes {
		if !p.IsValid() || p != p.Masked() || p.Addr().Zone() != "" {
			return sum, 0, fmt.Errorf("%w: prefix %d (%v) is not canonical", ErrBounds, id, p)
		}
		var a [16]byte
		fam := uint8(6)
		if p.Addr().Is4() {
			a4 := p.Addr().As4()
			copy(a[:], a4[:])
			fam = 4
		} else {
			a = p.Addr().As16()
		}
		prefixes = append(prefixes, a[:]...)
		prefixes = append(prefixes, fam, uint8(p.Bits())) //nolint:gosec // 0..128
	}
	origin := make([]uint32, 0, np*n)
	for slot, row := range st.Origin {
		if len(row) != n {
			return sum, 0, fmt.Errorf("%w: origin row %d has %d entries for %d prefixes", ErrBounds, slot, len(row), n)
		}
		origin = append(origin, row...)
	}
	setOff := make([]uint32, 1, len(st.Sets)+1)
	var asns []uint32
	for _, s := range st.Sets {
		asns = append(asns, s...)
		if uint64(len(asns)) > math.MaxUint32 { //nolint:gosec // a length
			return sum, 0, fmt.Errorf("%w: more than 2^32-1 ASNs in the sets", ErrBounds)
		}
		setOff = append(setOff, uint32(len(asns))) //nolint:gosec // checked above
	}
	h.asns = uint32(len(asns))                                                                               //nolint:gosec // checked above
	cursor := binary.LittleEndian.AppendUint64(make([]byte, 0, 8+len(st.CursorFile)), uint64(st.CursorTime)) //nolint:gosec // bit pattern
	cursor = append(cursor, st.CursorFile...)

	pending, err := pendingBytes(st)
	if err != nil {
		return sum, 0, err
	}

	data := [stateSections][]byte{
		peers, up, prefixes, bytesOf(origin), bytesOf(st.CurSet), bytesOf(st.CurPeers),
		bytesOf(setOff), bytesOf(asns), cursor, pending,
	}
	table := h.lengths()
	head := appendStateHeader(make([]byte, 0, stateHeaderSize+stateSections*entrySize), &h)
	return writeFile(w, head, table[:], data[:])
}

// LoadState reads the state object of size bytes that src holds. As Load does
// for a segment, it checks the header and the section table against each
// other and size before allocating what they say, then reads each section
// into the array it becomes (the prefixes and peers are decoded from theirs).
// The state owns its memory; its Sets share one backing array.
func LoadState(ctx context.Context, src io.ReaderAt, size int64) (*reduce.State, error) {
	if err := checkEndian(hostOne()); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("segment: load state: %w", err)
	}
	var stats LoadStats
	const tableEnd = stateHeaderSize + stateSections*entrySize
	buf := make([]byte, tableEnd)
	if size < tableEnd {
		return nil, fmt.Errorf("%w: %d bytes, header and section table have %d", ErrBounds, size, tableEnd)
	}
	if err := readFull(src, buf, 0, &stats); err != nil {
		return nil, fmt.Errorf("segment: read state header: %w", err)
	}
	h, err := parseStateHeader(buf)
	if err != nil {
		return nil, err
	}
	if err := h.checkCounts(); err != nil {
		return nil, err
	}
	if h.sectionCount != stateSections {
		return nil, fmt.Errorf("%w: %d sections, want %d", ErrBounds, h.sectionCount, stateSections)
	}
	table := h.lengths()
	if err := placeSections(buf[stateHeaderSize:], table[:], tableEnd, size); err != nil {
		return nil, err
	}

	r := sectionReader{ctx: ctx, src: src, st: &stats, table: table[:]}
	np, n := uint64(h.peers), uint64(h.prefixes)
	peers := readSection[uint8](&r, KindStatePeers, np*peerRecord)
	up := readSection[uint8](&r, KindStatePeerUp, np)
	prefixes := readSection[uint8](&r, KindStatePrefixes, n*prefixRecord)
	origin := readSection[uint32](&r, KindStateOrigin, np*n)
	curSet := readSection[uint32](&r, KindStateCurSet, n)
	curPeers := readSection[uint8](&r, KindStateCurPeers, n)
	setOff := readSection[uint32](&r, KindStateSetOff, uint64(h.sets)+1)
	asns := readSection[uint32](&r, KindStateSetASNs, uint64(h.asns))
	cursor := readSection[uint8](&r, KindStateCursor, 8+uint64(h.cursorLen))
	pending := readSection[uint8](&r, KindStatePending, uint64(h.pending)*pendingRecord)
	if r.err != nil {
		return nil, r.err
	}

	st := &reduce.State{
		Peers:      make([]mrt.PeerKey, np),
		PeerUp:     make([]bool, np),
		Prefixes:   make([]netip.Prefix, n),
		Origin:     make([][]uint32, np),
		CurSet:     curSet,
		CurPeers:   curPeers,
		Sets:       make([][]uint32, h.sets),
		CursorTime: int64(binary.LittleEndian.Uint64(cursor)), //nolint:gosec // bit pattern
		CursorFile: string(cursor[8:]),
	}
	for i := range st.Peers {
		rec := peers[i*peerRecord : (i+1)*peerRecord]
		a := [16]byte(rec[:16])
		p := &st.Peers[i]
		p.ASN = binary.LittleEndian.Uint32(rec[16:])
		fam, pad := rec[20], rec[21:24]
		if pad[0]|pad[1]|pad[2] != 0 {
			return nil, fmt.Errorf("%w: peer %d: padding is not zero", ErrBounds, i)
		}
		switch fam {
		case 0:
			if a != [16]byte{} {
				return nil, fmt.Errorf("%w: peer %d: an address without a family", ErrBounds, i)
			}
		case 4:
			if [12]byte(a[4:]) != [12]byte{} {
				return nil, fmt.Errorf("%w: peer %d: IPv4 address with more than 4 bytes", ErrBounds, i)
			}
			p.Addr = netip.AddrFrom4([4]byte(a[:4]))
		case 6:
			p.Addr = netip.AddrFrom16(a)
		default:
			return nil, fmt.Errorf("%w: peer %d: family %d", ErrBounds, i, fam)
		}
	}
	for i, u := range up {
		if u > 1 {
			return nil, fmt.Errorf("%w: peer %d: peer_up %d", ErrBounds, i, u)
		}
		st.PeerUp[i] = u == 1
	}
	for id := range st.Prefixes {
		rec := prefixes[id*prefixRecord : (id+1)*prefixRecord]
		a := [16]byte(rec[:16])
		fam, bits := rec[16], int(rec[17])
		var p netip.Prefix
		switch {
		case fam == 4 && bits <= 32 && [12]byte(a[4:]) == [12]byte{}:
			p = netip.PrefixFrom(netip.AddrFrom4([4]byte(a[:4])), bits)
		case fam == 6 && bits <= 128:
			p = netip.PrefixFrom(netip.AddrFrom16(a), bits)
		}
		if !p.IsValid() || p != p.Masked() {
			return nil, fmt.Errorf("%w: prefix %d: family %d, length %d, address % x", ErrBounds, id, fam, bits, a)
		}
		st.Prefixes[id] = p
	}
	for slot := range st.Origin {
		st.Origin[slot] = origin[uint64(slot)*n : uint64(slot+1)*n : uint64(slot+1)*n] //nolint:gosec // slot < 32
	}
	if setOff[0] != 0 || uint64(setOff[h.sets]) != uint64(h.asns) {
		return nil, fmt.Errorf("%w: set_off runs from %d to %d, there are %d ASNs", ErrBounds, setOff[0], setOff[h.sets], h.asns)
	}
	// Monotone from 0 to len(asns), so every set lies inside asns.
	for s := 1; s < len(setOff); s++ {
		if setOff[s] < setOff[s-1] {
			return nil, fmt.Errorf("%w: set_off decreases at %d", ErrBounds, s)
		}
	}
	for s := range st.Sets {
		lo, hi := setOff[s], setOff[s+1]
		st.Sets[s] = asns[lo:hi:hi]
	}
	if st.Pending, err = parsePending(pending, st); err != nil {
		return nil, err
	}
	return st, nil
}

// pendingBytes encodes st.Pending, each prefix by its reducer id.
func pendingBytes(st *reduce.State) ([]byte, error) {
	if len(st.Pending) == 0 {
		return nil, nil
	}
	ids := make(map[netip.Prefix]uint32, len(st.Prefixes))
	for id, p := range st.Prefixes {
		ids[p] = uint32(id) //nolint:gosec // at most MaxPrefixes
	}
	le := binary.LittleEndian
	b := make([]byte, 0, len(st.Pending)*pendingRecord)
	for i, c := range st.Pending {
		id, ok := ids[c.Prefix]
		if !ok || int(c.Set) >= len(st.Sets) {
			return nil, fmt.Errorf("%w: pending change %d: prefix %v, set %d of %d", ErrBounds, i, c.Prefix, c.Set, len(st.Sets))
		}
		b = le.AppendUint32(b, c.T)
		b = le.AppendUint32(b, id)
		b = le.AppendUint32(b, c.Set)
		b = append(b, c.PeersSeen, 0, 0, 0)
	}
	return b, nil
}

// parsePending decodes the pending section against st's prefixes and sets.
func parsePending(b []byte, st *reduce.State) ([]reduce.Change, error) {
	if len(b) == 0 {
		return nil, nil
	}
	le := binary.LittleEndian
	out := make([]reduce.Change, len(b)/pendingRecord)
	for i := range out {
		rec := b[i*pendingRecord : (i+1)*pendingRecord]
		id, set := le.Uint32(rec[4:]), le.Uint32(rec[8:])
		switch {
		case uint64(id) >= uint64(len(st.Prefixes)) || uint64(set) >= uint64(len(st.Sets)):
			return nil, fmt.Errorf("%w: pending change %d: prefix %d of %d, set %d of %d", ErrBounds, i, id, len(st.Prefixes), set, len(st.Sets))
		case rec[13]|rec[14]|rec[15] != 0:
			return nil, fmt.Errorf("%w: pending change %d: padding is not zero", ErrBounds, i)
		}
		out[i] = reduce.Change{T: le.Uint32(rec), Prefix: st.Prefixes[id], Set: set, PeersSeen: rec[12]}
	}
	return out, nil
}
