// Package mrt is a thin, defensive wrapper over GoBGP's MRT (RFC 6396) and
// BGP decoders. It turns RouteViews update files into per-prefix Update and
// StateChange values and table dumps into RIBEntry values.
//
// Safety rules, applied to every record before GoBGP sees it:
//   - the 12-byte MRT common header is read here, and a record whose declared
//     length exceeds MaxRecordBytes is skipped (counted in Stats.Skipped)
//     without allocating its body;
//   - a record GoBGP fails to decode (an error or a panic) is counted in
//     Stats.Errors and decoding continues with the next record;
//   - a stream that ends inside a record returns ErrTruncated (wrapped).
//
// Timestamps are whole seconds of collector receive time (BGP4MP_ET
// microseconds are dropped).
package mrt

import (
	"compress/bzip2"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"

	gmrt "github.com/osrg/gobgp/v3/pkg/packet/mrt"
)

// MaxRecordBytes is the largest MRT record body accepted. Larger records are
// skipped and counted (blueprint F3).
const MaxRecordBytes = 1 << 20

// ASSetOrigin is the origin reported when the last AS_PATH segment is an
// AS_SET (the origin is ambiguous). It sits in the reserved ASN range.
const ASSetOrigin uint32 = 0xFFFFFFFE

// ctxCheckEvery is how often (in records) the context is checked.
const ctxCheckEvery = 4096

var (
	// ErrRecordTooLarge describes a record longer than MaxRecordBytes. Such
	// records are skipped, not returned; the error exists for callers that
	// frame records themselves.
	ErrRecordTooLarge = errors.New("mrt: record exceeds MaxRecordBytes")
	// ErrTruncated is returned (wrapped) when the stream ends mid-record.
	ErrTruncated = errors.New("mrt: stream truncated mid-record")
)

// PeerKey identifies a BGP peer of the collector.
type PeerKey struct {
	Addr netip.Addr
	ASN  uint32
}

// Update is one prefix from one BGP UPDATE: an announcement, or a withdrawal
// when Withdraw is true (Origin and ASSet are then zero). Prefix is
// canonical (Masked).
type Update struct {
	T        uint32
	Peer     PeerKey
	Prefix   netip.Prefix
	Withdraw bool
	Origin   uint32
	ASSet    bool
}

// StateChange is a BGP FSM transition of a peer session (6 = Established).
type StateChange struct {
	T        uint32
	Peer     PeerKey
	Old, New uint16
}

// StateEstablished is the BGP FSM Established state.
const StateEstablished uint16 = uint16(gmrt.ESTABLISHED)

// RIBEntry is one peer's path for one prefix in a table dump. T is the dump
// timestamp from the MRT header.
type RIBEntry struct {
	T      uint32
	Peer   PeerKey
	Prefix netip.Prefix
	Origin uint32
	ASSet  bool
}

// Stats counts what a Read call saw.
//
//   - Records: MRT records whose header was read (including skipped ones).
//   - Updates: announcements emitted (one per prefix); Withdrawals: withdrawals
//     emitted (one per prefix); StateChanges; RIBEntries: entries emitted.
//   - Skipped: records not decoded on purpose: longer than MaxRecordBytes, or
//     of a type/subtype this reader does not model.
//   - Errors: records that failed to decode (GoBGP error or panic, or values
//     out of range). Decoding continues after them.
//   - CompressedBytes: bytes read from the file (only when the reader came from
//     Open); DecodedBytes: MRT bytes consumed.
type Stats struct {
	Records, Updates, Withdrawals, StateChanges, RIBEntries, Skipped, Errors int
	CompressedBytes, DecodedBytes                                            int64
}

// Add accumulates o into s.
func (s *Stats) Add(o Stats) {
	s.Records += o.Records
	s.Updates += o.Updates
	s.Withdrawals += o.Withdrawals
	s.StateChanges += o.StateChanges
	s.RIBEntries += o.RIBEntries
	s.Skipped += o.Skipped
	s.Errors += o.Errors
	s.CompressedBytes += o.CompressedBytes
	s.DecodedBytes += o.DecodedBytes
}

// compressedCounter is implemented by readers returned from Open.
type compressedCounter interface{ CompressedBytes() int64 }

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

type file struct {
	f  *os.File
	cr *countingReader
	r  io.Reader
}

func (f *file) Read(p []byte) (int, error) { return f.r.Read(p) }
func (f *file) Close() error               { return f.f.Close() }

// CompressedBytes reports the bytes read from the file so far.
func (f *file) CompressedBytes() int64 { return f.cr.n }

// Open opens an MRT file, decompressing it with bzip2 when the name ends in
// .bz2. The returned reader counts the compressed bytes it reads; ReadUpdates
// and ReadRIB report them in Stats.CompressedBytes.
func Open(path string) (io.ReadCloser, error) {
	f, err := os.Open(path) //nolint:gosec // operator-supplied data path
	if err != nil {
		return nil, fmt.Errorf("mrt: open: %w", err)
	}
	cr := &countingReader{r: f}
	var r io.Reader = cr
	if strings.HasSuffix(path, ".bz2") {
		r = bzip2.NewReader(cr)
	}
	return &file{f: f, cr: cr, r: r}, nil
}

// recordReader frames MRT records. The body buffer is reused between
// records, so nothing may keep a reference to it after the record is handled.
type recordReader struct {
	r       io.Reader
	hdr     [gmrt.MRT_COMMON_HEADER_LEN]byte
	buf     []byte
	skip    [4096]byte
	decoded int64
}

// next reads one record. It returns io.EOF at a clean end of stream and
// ErrTruncated (wrapped) when the stream ends inside a record. hdrRead is
// true once a complete header was read; skipped is true (and body nil) for a
// record longer than MaxRecordBytes.
func (rr *recordReader) next() (h gmrt.MRTHeader, body []byte, hdrRead, skipped bool, err error) {
	n, err := io.ReadFull(rr.r, rr.hdr[:])
	rr.decoded += int64(n)
	if err != nil {
		if errors.Is(err, io.EOF) && n == 0 {
			return h, nil, false, false, io.EOF
		}
		return h, nil, false, false, readErr("header", err)
	}
	if err := h.DecodeFromBytes(rr.hdr[:]); err != nil {
		return h, nil, false, false, fmt.Errorf("mrt: header: %w", err)
	}
	if h.Len > MaxRecordBytes {
		return h, nil, true, true, rr.discard(int64(h.Len))
	}
	size := int(h.Len)
	if cap(rr.buf) < size {
		rr.buf = make([]byte, size, max(size, min(2*cap(rr.buf), MaxRecordBytes)))
	}
	body = rr.buf[:size]
	n, err = io.ReadFull(rr.r, body)
	rr.decoded += int64(n)
	if err != nil {
		return h, nil, true, false, readErr("body", err)
	}
	return h, body, true, false, nil
}

// discard skips n body bytes through a fixed scratch array, so an oversized
// record costs no allocation.
func (rr *recordReader) discard(n int64) error {
	for n > 0 {
		chunk := rr.skip[:min(n, int64(len(rr.skip)))]
		got, err := io.ReadFull(rr.r, chunk)
		rr.decoded += int64(got)
		n -= int64(got)
		if err != nil {
			return readErr("oversized body", err)
		}
	}
	return nil
}

func readErr(what string, err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("mrt: %s: %w", what, ErrTruncated)
	}
	return fmt.Errorf("mrt: %s: %w", what, err)
}

// outcome is the result of decoding one record.
type outcome int

const (
	decoded outcome = iota // decoded; emit its values
	ignored                // valid but carries nothing to emit (e.g. KEEPALIVE)
	skipped                // not modelled; counted in Stats.Skipped
	bad                    // failed to decode; counted in Stats.Errors
)

// loop frames every record in r, runs decode on it (recovering GoBGP panics
// as decode failures) and, for decoded records, runs emit, which calls the
// user's callbacks outside the recover so their panics propagate.
func loop(ctx context.Context, r io.Reader, decode func(h *gmrt.MRTHeader, body []byte) outcome, emit func(st *Stats) error) (st Stats, err error) {
	rr := &recordReader{r: r}
	defer func() {
		st.DecodedBytes = rr.decoded
		if cc, ok := r.(compressedCounter); ok {
			st.CompressedBytes = cc.CompressedBytes()
		}
	}()
	if err := ctx.Err(); err != nil {
		return st, fmt.Errorf("mrt: %w", err)
	}
	for {
		h, body, hdrRead, skip, err := rr.next()
		if hdrRead {
			st.Records++
		}
		if skip {
			st.Skipped++
		}
		if errors.Is(err, io.EOF) {
			return st, nil
		}
		if err != nil {
			return st, err
		}
		if !skip {
			switch safeDecode(decode, &h, body) {
			case decoded:
				if err := emit(&st); err != nil {
					return st, fmt.Errorf("mrt: callback: %w", err)
				}
			case skipped:
				st.Skipped++
			case bad:
				st.Errors++
			case ignored:
			}
		}
		if st.Records%ctxCheckEvery == 0 {
			if err := ctx.Err(); err != nil {
				return st, fmt.Errorf("mrt: %w", err)
			}
		}
	}
}

// safeDecode runs decode and turns a panic inside GoBGP into a decode
// failure. User callbacks never run under this recover.
func safeDecode(decode func(h *gmrt.MRTHeader, body []byte) outcome, h *gmrt.MRTHeader, body []byte) (o outcome) {
	defer func() {
		if recover() != nil {
			o = bad
		}
	}()
	return decode(h, body)
}

// addrFrom converts a GoBGP net.IP (4 or 16 bytes) to a netip.Addr, with
// IPv4-mapped addresses unmapped.
func addrFrom(ip net.IP) (netip.Addr, bool) {
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.Addr{}, false
	}
	return a.Unmap(), true
}
