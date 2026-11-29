package mrt

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"strconv"
	"testing"

	gmrt "github.com/osrg/gobgp/v3/pkg/packet/mrt"
)

// Malformed records for the GoBGP advisories that apply to v3.37.0's
// decoders (docs/VERSIONS.md, "GoBGP advisories"). Each must count as one
// Errors and never panic, emit values, or stop decoding of the next record.
// The same inputs seed FuzzReadUpdates and FuzzReadRIB.

type namedInput struct {
	name string
	rec  []byte // one MRT record
}

var bgpMarker = bytes.Repeat([]byte{0xff}, 16)

// bgpMessage frames a BGP message body; declLen overrides the length field
// when non-zero (to reproduce inconsistent upstream proof-of-concepts).
func bgpMessage(typ byte, body []byte, declLen int) []byte {
	l := 19 + len(body)
	if declLen != 0 {
		l = declLen
	}
	m := append(append(bytes.Clone(bgpMarker), u16(l)...), typ)
	return append(m, body...)
}

func updateMRT(bgpMsg []byte) []byte {
	return mrtRecord(1, gmrt.BGP4MP, uint16(gmrt.MESSAGE_AS4), append(bgp4mpHeader(true, 64500, testPeer), bgpMsg...))
}

// Well-formed attributes used to build otherwise valid UPDATEs.
var (
	attrOrigin  = []byte{0x40, 0x01, 0x01, 0x00}
	attrASPath  = []byte{0x40, 0x02, 0x06, 0x02, 0x01, 0x00, 0x00, 0xfb, 0xf4} // SEQ [64500], 4-byte
	attrNextHop = []byte{0x40, 0x03, 0x04, 192, 0, 2, 1}
	nlri24      = []byte{24, 198, 51, 100} // 198.51.100.0/24
)

func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func u16(n int) []byte { return binary.BigEndian.AppendUint16(nil, uint16(n)) } //nolint:gosec // test sizes are small

func malformedUpdates() []namedInput {
	return []namedInput{
		{
			// GO-2026-4736 / CVE-2026-30405, upstream regression input
			// (gobgp issue #3305): NEXT_HOP of length 2.
			"CVE-2026-30405 NEXT_HOP length 2",
			updateMRT([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
				0x00, 0x28, 0x02, 0x00, 0x00, 0x00, 0x0d, 0x40, 0x01, 0x01, 0x02, 0x40, 0x02, 0x00,
				0x40, 0x03, 0x02, 0x01, 0x02, 0x01, 0x18, 0xc0, 0xa8, 0x01}),
		},
		{
			// GO-2026-5198 / CVE-2026-41642 proof-of-concept payload 1,
			// verbatim (its length fields are inconsistent).
			"CVE-2026-41642 PoC unknown well-known attribute",
			updateMRT(bgpMessage(2, []byte{0x00, 0x00, 0x00, 0x04, 0x40, 0xee, 0x00}, 23)),
		},
		{
			// The same attack, consistently framed and announcing a prefix.
			"CVE-2026-41642 unknown well-known attribute with NLRI",
			updateMRT(bgpMessage(2, cat(u16(0), u16(len(attrOrigin)+len(attrASPath)+len(attrNextHop)+3),
				attrOrigin, attrASPath, attrNextHop, []byte{0x40, 0xee, 0x00}, nlri24), 0)),
		},
		{
			// GoBGP 9ce8936 (v4 only): withdrawn-routes length 1 holds a
			// 4-byte prefix; v3 wraps routelen and reads on.
			"withdrawn routes length underflow",
			updateMRT(bgpMessage(2, cat(u16(1), nlri24, u16(0)), 0)),
		},
		{
			// GoBGP 9ce8936: total path attribute length 3 holds a 4-byte
			// ORIGIN; v3 wraps pathlen and reads the NLRI as attributes.
			"path attribute length underflow",
			updateMRT(bgpMessage(2, cat(u16(0), u16(3), attrOrigin, attrASPath, attrNextHop, nlri24), 0)),
		},
		{
			// GO-2026-5713 / CVE-2026-37461 code path: IPv6 extended
			// communities (type 25) with an 8-byte value.
			"CVE-2026-37461 IPv6 extended communities length 8",
			updateMRT(bgpMessage(2, cat(u16(0), u16(len(attrOrigin)+len(attrASPath)+len(attrNextHop)+11),
				attrOrigin, attrASPath, attrNextHop, []byte{0xc0, 25, 8, 0, 2, 1, 2, 3, 4, 5, 6}, nlri24), 0)),
		},
		{
			"withdrawn prefix longer than 32 bits",
			updateMRT(bgpMessage(2, cat(u16(5), []byte{33, 1, 2, 3, 4}, u16(0)), 0)),
		},
		{
			"BGP length field past the record",
			updateMRT(bgpMessage(2, cat(u16(0), u16(0)), 4000)),
		},
	}
}

// ribPrelude returns the fixture's PEER_INDEX_TABLE record and its first
// RIB record.
func ribPrelude(tb testing.TB) (pit, good []byte) {
	tb.Helper()
	fix, err := os.ReadFile(ribFixture)
	if err != nil {
		tb.Fatal(err)
	}
	l := binary.BigEndian.Uint32(fix[8:12])
	pit, rest := fix[:12+l], fix[12+l:]
	return pit, rest[:12+binary.BigEndian.Uint32(rest[8:12])]
}

// tinyPeerIndex is a PEER_INDEX_TABLE record with one IPv4 peer
// (192.0.2.1, AS64500, 2-byte ASN).
var tinyPeerIndex = mrtRecord(ribDumpTime, gmrt.TABLE_DUMPv2, uint16(gmrt.PEER_INDEX_TABLE),
	[]byte{192, 0, 2, 9, 0, 0, 0, 1, 0, 192, 0, 2, 1, 192, 0, 2, 1, 0xfb, 0xf4})

func ribRecord(sub gmrt.MRTSubTypeTableDumpv2, body []byte) []byte {
	return mrtRecord(ribDumpTime, gmrt.TABLE_DUMPv2, uint16(sub), body)
}

// ribEntry is peer index 0, originated time 1, then attrLen and attrs.
func ribEntry(attrLen int, attrs []byte) []byte {
	return cat([]byte{0, 0, 0, 0, 0, 1}, u16(attrLen), attrs)
}

func malformedRIBs() []namedInput {
	seqPfx := []byte{0, 0, 0, 1, 8, 10} // sequence 1, prefix 10.0.0.0/8
	attrs := cat(attrOrigin, attrASPath, attrNextHop)
	return []namedInput{
		{
			// GO-2026-5427 / CVE-2026-7736 (v4 only; same loop in v3's
			// RibEntry.DecodeFromBytes): attribute length 2 holds a 4-byte
			// ORIGIN, the uint16 wraps and the next entry is read as
			// attributes.
			"CVE-2026-7736 attribute length underflow",
			ribRecord(gmrt.RIB_IPV4_UNICAST, cat(seqPfx, u16(2), ribEntry(2, attrs), ribEntry(len(attrs), attrs))),
		},
		{
			"attribute length past the record",
			ribRecord(gmrt.RIB_IPV4_UNICAST, cat(seqPfx, u16(1), ribEntry(200, attrs))),
		},
		{
			// v3 slices data[6:10] of an add-path entry with only 8 bytes.
			"add-path entry shorter than its fixed part",
			ribRecord(gmrt.RIB_IPV4_UNICAST_ADDPATH, cat(seqPfx, u16(1), []byte{0, 0, 0, 0, 0, 1, 0, 0})),
		},
		{
			"entry count larger than the entries",
			ribRecord(gmrt.RIB_IPV4_UNICAST, cat(seqPfx, u16(3), ribEntry(len(attrs), attrs))),
		},
		{
			"prefix longer than 32 bits",
			ribRecord(gmrt.RIB_IPV4_UNICAST, cat([]byte{0, 0, 0, 1, 33, 10, 0, 0, 0, 0}, u16(1), ribEntry(len(attrs), attrs))),
		},
		{
			// v3 Rib.DecodeFromBytes reads the entry count past the end.
			"body ends after the prefix",
			ribRecord(gmrt.RIB_IPV4_UNICAST, []byte{0, 0, 0, 0, 0}),
		},
		{
			"peer index out of range",
			ribRecord(gmrt.RIB_IPV4_UNICAST, cat(seqPfx, u16(1), cat([]byte{0x03, 0xe7, 0, 0, 0, 1}, u16(len(attrs)), attrs))),
		},
		{
			"IPv6 extended communities length 8 in a RIB entry",
			ribRecord(gmrt.RIB_IPV4_UNICAST, cat(seqPfx, u16(1), ribEntry(len(attrs)+11, cat(attrs, []byte{0xc0, 25, 8, 0, 2, 1, 2, 3, 4, 5, 6})))),
		},
	}
}

func TestMalformedUpdatesCountedNotFatal(t *testing.T) {
	fix := readFixture(t, updatesFixture)
	good := fix[:12+binary.BigEndian.Uint32(fix[8:12])]
	want, _, _ := collectUpdates(t, good)
	for _, tc := range malformedUpdates() {
		t.Run(tc.name, func(t *testing.T) {
			bad, _, st := collectUpdates(t, tc.rec)
			if st.Records != 1 || st.Errors != 1 || len(bad) != 0 {
				t.Fatalf("alone: %d updates, stats %+v; want 1 error and nothing emitted", len(bad), st)
			}
			got, _, st := collectUpdates(t, cat(tc.rec, good))
			if st.Records != 2 || st.Errors != 1 || len(got) != len(want) {
				t.Fatalf("followed by a good record: %d updates (want %d), stats %+v", len(got), len(want), st)
			}
		})
	}
}

func TestMalformedRIBsCountedNotFatal(t *testing.T) {
	pit, good := ribPrelude(t)
	goodSt, err := ReadRIB(context.Background(), bytes.NewReader(cat(pit, good)), nil)
	if err != nil || goodSt.RIBEntries == 0 {
		t.Fatalf("good record: %+v, %v", goodSt, err)
	}
	for _, tc := range malformedRIBs() {
		t.Run(tc.name, func(t *testing.T) {
			st, err := ReadRIB(context.Background(), bytes.NewReader(cat(pit, tc.rec, good)), func(e RIBEntry) error {
				if e.Prefix.Addr().As4()[0] == 10 {
					t.Errorf("entry emitted from the malformed record: %+v", e)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if st.Records != 3 || st.Errors != 1 || st.RIBEntries != goodSt.RIBEntries {
				t.Fatalf("stats %+v; want 3 records, 1 error, %d entries", st, goodSt.RIBEntries)
			}
		})
	}
}

// TestGoBGPPanicIsRecovered shows GoBGP v3.37.0 does panic on a short RIB
// body, and that safeDecode turns that panic into one bad record.
func TestGoBGPPanicIsRecovered(t *testing.T) {
	h := gmrt.MRTHeader{Type: gmrt.TABLE_DUMPv2, SubType: uint16(gmrt.RIB_IPV4_UNICAST), Len: 5}
	body := []byte{0, 0, 0, 0, 0}
	panicked := func() (p bool) {
		defer func() { p = recover() != nil }()
		_, _ = gmrt.ParseMRTBody(&h, body)
		return false
	}()
	if !panicked {
		t.Skip("GoBGP no longer panics on this input; the precheck still rejects it")
	}
	o := safeDecode(func(h *gmrt.MRTHeader, b []byte) outcome {
		_, _ = gmrt.ParseMRTBody(h, b)
		return decoded
	}, &h, body)
	if o != bad {
		t.Fatalf("outcome = %v, want bad", o)
	}
}

// TestPanicInDecodeIsContained: any panic while decoding one record, from
// any cause, costs that record only.
func TestPanicInDecodeIsContained(t *testing.T) {
	fix := readFixture(t, updatesFixture)
	n := 0
	emitted := 0
	st, err := loop(context.Background(), bytes.NewReader(fix), func(*gmrt.MRTHeader, []byte) outcome {
		n++
		if n%3 == 0 {
			panic("decode failure in record " + strconv.Itoa(n))
		}
		return decoded
	}, func(*Stats) error { emitted++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if st.Records != 300 || st.Errors != 100 || emitted != 200 {
		t.Fatalf("stats %+v, emitted %d; want 300 records, 100 errors, 200 emitted", st, emitted)
	}
}
