package mrt

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"testing"

	"github.com/osrg/gobgp/v3/pkg/packet/bgp"
	gmrt "github.com/osrg/gobgp/v3/pkg/packet/mrt"
)

const (
	updatesFixture = "testdata/updates-head.mrt"
	ribFixture     = "testdata/rib-head.mrt"
	fixtureStart   = 1524567600 // 2018-04-24T11:00:00Z, updates.20180424.1100
	ribDumpTime    = 1524571200 // 2018-04-24T12:00:00Z, rib.20180424.1200
)

func readFixture(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // fixed test fixture path
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestReadUpdatesFixture(t *testing.T) {
	b := readFixture(t, updatesFixture)
	var ups []Update
	st, err := ReadUpdates(context.Background(), bytes.NewReader(b),
		func(u Update) error { ups = append(ups, u); return nil },
		func(StateChange) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	// Exact counts for the first 300 records of updates.20180424.1100
	// (294 BGP4MP MESSAGE_AS4 + 6 BGP4MP MESSAGE, no state changes).
	want := Stats{Records: 300, Updates: 667, Withdrawals: 39, DecodedBytes: int64(len(b))}
	if st != want {
		t.Fatalf("stats = %+v, want %+v", st, want)
	}
	if len(ups) != want.Updates+want.Withdrawals {
		t.Fatalf("callbacks = %d, want %d", len(ups), want.Updates+want.Withdrawals)
	}
	for _, u := range ups {
		checkCanonical(t, u.Prefix)
		if u.T < fixtureStart || u.T >= fixtureStart+900 {
			t.Errorf("T %d outside the 11:00 file", u.T)
		}
		if u.Withdraw && (u.Origin != 0 || u.ASSet) {
			t.Errorf("withdrawal with origin: %+v", u)
		}
		if !u.Withdraw && u.Origin == 0 {
			t.Errorf("announcement without origin: %+v", u)
		}
		if !u.Peer.Addr.IsValid() || u.Peer.ASN == 0 {
			t.Errorf("bad peer: %+v", u.Peer)
		}
	}
}

func TestReadRIBFixture(t *testing.T) {
	b := readFixture(t, ribFixture)
	peers := map[PeerKey]bool{}
	n := 0
	st, err := ReadRIB(context.Background(), bytes.NewReader(b), func(e RIBEntry) error {
		n++
		peers[e.Peer] = true
		checkCanonical(t, e.Prefix)
		if e.T != ribDumpTime {
			t.Errorf("T = %d, want dump time %d", e.T, ribDumpTime)
		}
		if !e.Prefix.Addr().Is4() {
			t.Errorf("IPv6 prefix in an IPv4-only dump: %v", e.Prefix)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// PEER_INDEX_TABLE + 82 RIB_IPV4_UNICAST records of rib.20180424.1200.
	want := Stats{Records: 83, RIBEntries: 3636, DecodedBytes: int64(len(b))}
	if st != want {
		t.Fatalf("stats = %+v, want %+v", st, want)
	}
	if n != want.RIBEntries || len(peers) != 46 {
		t.Fatalf("entries = %d, peers = %d; want %d, 46", n, len(peers), want.RIBEntries)
	}
}

func TestOpenBzip2MatchesPlain(t *testing.T) {
	ctx := context.Background()
	plain, err := Open(updatesFixture)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = plain.Close() }() // read-only
	bz, err := Open(updatesFixture + ".bz2")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bz.Close() }() // read-only
	a, err := ReadUpdates(ctx, plain, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := ReadUpdates(ctx, bz, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(updatesFixture + ".bz2")
	if err != nil {
		t.Fatal(err)
	}
	if b.CompressedBytes != fi.Size() || a.CompressedBytes != a.DecodedBytes {
		t.Fatalf("compressed bytes: bz2 %d (file %d), plain %d (decoded %d)", b.CompressedBytes, fi.Size(), a.CompressedBytes, a.DecodedBytes)
	}
	b.CompressedBytes, a.CompressedBytes = 0, 0
	if a != b {
		t.Fatalf("bz2 stats %+v != plain %+v", b, a)
	}
}

func checkCanonical(t *testing.T, p netip.Prefix) {
	t.Helper()
	if !p.IsValid() || p != p.Masked() {
		t.Errorf("prefix %v is not canonical", p)
	}
}

// --- crafted records ---

// mrtRecord frames body with a 12-byte MRT common header.
func mrtRecord(ts uint32, typ gmrt.MRTType, sub uint16, body []byte) []byte {
	b := make([]byte, 12, 12+len(body))
	binary.BigEndian.PutUint32(b[0:], ts)
	binary.BigEndian.PutUint16(b[4:], uint16(typ))
	binary.BigEndian.PutUint16(b[6:], sub)
	binary.BigEndian.PutUint32(b[8:], uint32(len(body))) //nolint:gosec // test bodies are < 1 MiB
	return append(b, body...)
}

// bgp4mpHeader builds a BGP4MP message/state-change header for an IPv4 peer.
func bgp4mpHeader(as4 bool, peerAS uint32, peer netip.Addr) []byte {
	var b []byte
	if as4 {
		b = binary.BigEndian.AppendUint32(b, peerAS)
		b = binary.BigEndian.AppendUint32(b, 6447)
	} else {
		b = binary.BigEndian.AppendUint16(b, uint16(peerAS)) //nolint:gosec // 2-byte ASN by construction
		b = binary.BigEndian.AppendUint16(b, 6447)
	}
	b = binary.BigEndian.AppendUint16(b, 0)          // interface index
	b = binary.BigEndian.AppendUint16(b, bgp.AFI_IP) // address family
	p := peer.As4()
	b = append(b, p[:]...)
	return append(b, 128, 223, 51, 102) // local (collector) address
}

func bgpBytes(t *testing.T, m *bgp.BGPMessage, opts ...*bgp.MarshallingOption) []byte {
	t.Helper()
	b, err := m.Serialize(opts...)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

var testPeer = netip.MustParseAddr("192.0.2.1")

func updateRecord(t *testing.T, ts uint32, sub gmrt.MRTSubTypeBGP4MP, peerAS uint32, m *bgp.BGPMessage, opts ...*bgp.MarshallingOption) []byte {
	t.Helper()
	as4 := sub == gmrt.MESSAGE_AS4 || sub == gmrt.MESSAGE_AS4_ADDPATH
	body := append(bgp4mpHeader(as4, peerAS, testPeer), bgpBytes(t, m, opts...)...)
	return mrtRecord(ts, gmrt.BGP4MP, uint16(sub), body)
}

func collectUpdates(t *testing.T, rec []byte) ([]Update, []StateChange, Stats) {
	t.Helper()
	var ups []Update
	var scs []StateChange
	st, err := ReadUpdates(context.Background(), bytes.NewReader(rec),
		func(u Update) error { ups = append(ups, u); return nil },
		func(s StateChange) error { scs = append(scs, s); return nil })
	if err != nil {
		t.Fatal(err)
	}
	return ups, scs, st
}

func as4Path(segs ...*bgp.As4PathParam) *bgp.PathAttributeAsPath {
	v := make([]bgp.AsPathParamInterface, len(segs))
	for i, s := range segs {
		v[i] = s
	}
	return bgp.NewPathAttributeAsPath(v)
}

func TestIPv6MPReachAndUnreach(t *testing.T) {
	m := bgp.NewBGPUpdateMessage(nil, []bgp.PathAttributeInterface{
		bgp.NewPathAttributeOrigin(0),
		as4Path(bgp.NewAs4PathParam(bgp.BGP_ASPATH_ATTR_TYPE_SEQ, []uint32{64500, 4200000000})),
		bgp.NewPathAttributeMpReachNLRI("2001:db8::1", []bgp.AddrPrefixInterface{bgp.NewIPv6AddrPrefix(32, "2001:db8::")}),
		bgp.NewPathAttributeMpUnreachNLRI([]bgp.AddrPrefixInterface{bgp.NewIPv6AddrPrefix(48, "2001:db8:ffff::")}),
	}, nil)
	ups, _, st := collectUpdates(t, updateRecord(t, 100, gmrt.MESSAGE_AS4, 64500, m))
	if st.Updates != 1 || st.Withdrawals != 1 || st.Errors != 0 {
		t.Fatalf("stats = %+v", st)
	}
	want := []Update{
		{T: 100, Peer: PeerKey{testPeer, 64500}, Prefix: netip.MustParsePrefix("2001:db8:ffff::/48"), Withdraw: true},
		{T: 100, Peer: PeerKey{testPeer, 64500}, Prefix: netip.MustParsePrefix("2001:db8::/32"), Origin: 4200000000},
	}
	if len(ups) != 2 || ups[0] != want[0] || ups[1] != want[1] {
		t.Fatalf("updates = %+v, want %+v", ups, want)
	}
}

func TestASSetOrigin(t *testing.T) {
	for _, tc := range []struct {
		name   string
		segs   []*bgp.As4PathParam
		origin uint32
		set    bool
	}{
		{"set last", []*bgp.As4PathParam{
			bgp.NewAs4PathParam(bgp.BGP_ASPATH_ATTR_TYPE_SEQ, []uint32{64500, 64501}),
			bgp.NewAs4PathParam(bgp.BGP_ASPATH_ATTR_TYPE_SET, []uint32{64502, 64503}),
		}, ASSetOrigin, true},
		{"set then seq", []*bgp.As4PathParam{
			bgp.NewAs4PathParam(bgp.BGP_ASPATH_ATTR_TYPE_SET, []uint32{64502, 64503}),
			bgp.NewAs4PathParam(bgp.BGP_ASPATH_ATTR_TYPE_SEQ, []uint32{64500, 64501}),
		}, 64501, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := bgp.NewBGPUpdateMessage(nil, []bgp.PathAttributeInterface{
				bgp.NewPathAttributeOrigin(0), as4Path(tc.segs...), bgp.NewPathAttributeNextHop("192.0.2.1"),
			}, []*bgp.IPAddrPrefix{bgp.NewIPAddrPrefix(24, "198.51.100.0")})
			ups, _, _ := collectUpdates(t, updateRecord(t, 1, gmrt.MESSAGE_AS4, 64500, m))
			if len(ups) != 1 || ups[0].Origin != tc.origin || ups[0].ASSet != tc.set {
				t.Fatalf("updates = %+v, want origin %d set %v", ups, tc.origin, tc.set)
			}
		})
	}
}

func TestAS4PathGivesOrigin(t *testing.T) {
	// A 2-byte session (BGP4MP MESSAGE): AS_PATH carries AS_TRANS, the real
	// 4-byte origin is in AS4_PATH (RFC 6793).
	m := bgp.NewBGPUpdateMessage(nil, []bgp.PathAttributeInterface{
		bgp.NewPathAttributeOrigin(0),
		bgp.NewPathAttributeAsPath([]bgp.AsPathParamInterface{
			bgp.NewAsPathParam(bgp.BGP_ASPATH_ATTR_TYPE_SEQ, []uint16{64500, bgp.AS_TRANS}),
		}),
		bgp.NewPathAttributeNextHop("192.0.2.1"),
		bgp.NewPathAttributeAs4Path([]*bgp.As4PathParam{
			bgp.NewAs4PathParam(bgp.BGP_ASPATH_ATTR_TYPE_SEQ, []uint32{4200000001}),
		}),
	}, []*bgp.IPAddrPrefix{bgp.NewIPAddrPrefix(24, "198.51.100.0")})
	ups, _, _ := collectUpdates(t, updateRecord(t, 1, gmrt.MESSAGE, 64500, m))
	if len(ups) != 1 || ups[0].Origin != 4200000001 {
		t.Fatalf("updates = %+v, want origin 4200000001", ups)
	}
}

func TestStateChange(t *testing.T) {
	body := append(bgp4mpHeader(true, 4200000002, testPeer), 0, 6, 0, 1) // Established -> Idle
	_, scs, st := collectUpdates(t, mrtRecord(7, gmrt.BGP4MP, uint16(gmrt.STATE_CHANGE_AS4), body))
	want := StateChange{T: 7, Peer: PeerKey{testPeer, 4200000002}, Old: StateEstablished, New: 1}
	if st.StateChanges != 1 || len(scs) != 1 || scs[0] != want {
		t.Fatalf("state changes = %+v (stats %+v), want %+v", scs, st, want)
	}
}

func TestBGP4MPExtendedTimestamp(t *testing.T) {
	rec := readFixture(t, updatesFixture)
	l := binary.BigEndian.Uint32(rec[8:12])
	first := rec[:12+l]
	plain, _, _ := collectUpdates(t, first)

	body := append([]byte{0, 0x0F, 0x42, 0x3F}, first[12:]...) // 999,999 µs
	et := mrtRecord(binary.BigEndian.Uint32(first[0:4]), gmrt.BGP4MP_ET, binary.BigEndian.Uint16(first[6:8]), body)
	got, _, st := collectUpdates(t, et)
	if st.Errors != 0 || len(got) == 0 || len(got) != len(plain) {
		t.Fatalf("ET decode: %d updates (stats %+v), plain %d", len(got), st, len(plain))
	}
	for i := range got {
		if got[i] != plain[i] {
			t.Fatalf("ET update %d = %+v, want %+v", i, got[i], plain[i])
		}
	}
}

func TestAddPathMessage(t *testing.T) {
	nlri := bgp.NewIPAddrPrefix(24, "198.51.100.0")
	nlri.SetPathIdentifier(42)
	m := bgp.NewBGPUpdateMessage(nil, []bgp.PathAttributeInterface{
		bgp.NewPathAttributeOrigin(0),
		as4Path(bgp.NewAs4PathParam(bgp.BGP_ASPATH_ATTR_TYPE_SEQ, []uint32{64500, 64999})),
		bgp.NewPathAttributeNextHop("192.0.2.1"),
	}, []*bgp.IPAddrPrefix{nlri})
	ups, _, st := collectUpdates(t, updateRecord(t, 1, gmrt.MESSAGE_AS4_ADDPATH, 64500, m, addPathOpt))
	if st.Errors != 0 || len(ups) != 1 || ups[0].Prefix != netip.MustParsePrefix("198.51.100.0/24") || ups[0].Origin != 64999 {
		t.Fatalf("add-path updates = %+v (stats %+v)", ups, st)
	}
}

// zeros is an endless source of zero bytes, so a huge record body costs the
// test no memory either.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestOversizedRecordSkippedWithoutAllocating(t *testing.T) {
	fix := readFixture(t, updatesFixture)
	first := fix[:12+binary.BigEndian.Uint32(fix[8:12])]
	const huge = 64 << 20 // 64 MiB body, never held in memory
	hdr := mrtRecord(1, gmrt.BGP4MP, uint16(gmrt.MESSAGE_AS4), nil)
	binary.BigEndian.PutUint32(hdr[8:12], huge)
	stream := func() io.Reader {
		return io.MultiReader(bytes.NewReader(hdr), io.LimitReader(zeros{}, huge), bytes.NewReader(first))
	}

	st, err := ReadUpdates(context.Background(), stream(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.Records != 2 || st.Skipped != 1 || st.Errors != 0 || st.Updates == 0 {
		t.Fatalf("stats = %+v", st)
	}

	var before, after runtime.MemStats
	r := stream()
	runtime.ReadMemStats(&before)
	if _, err := ReadUpdates(context.Background(), r, nil, nil); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > 256<<10 {
		t.Fatalf("allocated %d bytes reading past a %d-byte record; the body must not be allocated", got, huge)
	}
}

func TestTruncatedStream(t *testing.T) {
	fix := readFixture(t, updatesFixture)
	firstLen := 12 + int(binary.BigEndian.Uint32(fix[8:12]))
	oversized := mrtRecord(1, gmrt.BGP4MP, uint16(gmrt.MESSAGE_AS4), nil)
	binary.BigEndian.PutUint32(oversized[8:12], MaxRecordBytes+1)
	for _, tc := range []struct {
		name    string
		in      []byte
		records int
	}{
		{"mid-body", fix[:len(fix)-5], 300},
		{"mid-header", fix[:firstLen+5], 1},
		{"mid-oversized-body", append(oversized, make([]byte, 100)...), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := ReadUpdates(context.Background(), bytes.NewReader(tc.in), nil, nil)
			if !errors.Is(err, ErrTruncated) {
				t.Fatalf("err = %v, want ErrTruncated", err)
			}
			if st.Records != tc.records || st.DecodedBytes != int64(len(tc.in)) {
				t.Fatalf("stats = %+v, want %d records, %d bytes", st, tc.records, len(tc.in))
			}
		})
	}
	// The RIB reader truncates the same way.
	rib := readFixture(t, ribFixture)
	if _, err := ReadRIB(context.Background(), bytes.NewReader(rib[:len(rib)/2]), nil); !errors.Is(err, ErrTruncated) {
		t.Fatalf("RIB err = %v, want ErrTruncated", err)
	}
}

func TestBadRecordCountedAndDecodingContinues(t *testing.T) {
	fix := bytes.Clone(readFixture(t, updatesFixture))
	// Corrupt the BGP length field of the first record's BGP message so that
	// GoBGP rejects it (BGP4MP AS4 header: 8 + 4 + 8 bytes, then 16-byte marker).
	off := 12 + 20 + 16
	binary.BigEndian.PutUint16(fix[off:], 0xFFFF)
	st, err := ReadUpdates(context.Background(), bytes.NewReader(fix), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.Records != 300 || st.Errors != 1 || st.Updates+st.Withdrawals == 0 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestGoBGPPanicCountedAsError(t *testing.T) {
	// A RIB_IPV4_UNICAST body of sequence number + a /0 prefix and nothing
	// else makes GoBGP v3.37.0 slice past the end (entry count). The
	// precheck now rejects it first; either way it must be one counted
	// error, not a crash (TestGoBGPPanicIsRecovered covers the recover).
	pit := mrtRecord(1, gmrt.TABLE_DUMPv2, uint16(gmrt.PEER_INDEX_TABLE),
		[]byte{192, 0, 2, 9, 0, 0, 0, 1, 0, 192, 0, 2, 1, 192, 0, 2, 1, 0xFB, 0xF4})
	rib := mrtRecord(1, gmrt.TABLE_DUMPv2, uint16(gmrt.RIB_IPV4_UNICAST), []byte{0, 0, 0, 0, 0})
	fix := readFixture(t, ribFixture)
	l := binary.BigEndian.Uint32(fix[8:12])
	good := fix[12+l:] // all RIB records after the real peer index table
	good = good[:12+binary.BigEndian.Uint32(good[8:12])]

	in := append(append(append(pit, rib...), fix[:12+l]...), good...)
	st, err := ReadRIB(context.Background(), bytes.NewReader(in), nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.Records != 4 || st.Errors != 1 || st.RIBEntries == 0 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestRIBBeforePeerIndexIsError(t *testing.T) {
	fix := readFixture(t, ribFixture)
	l := binary.BigEndian.Uint32(fix[8:12])
	st, err := ReadRIB(context.Background(), bytes.NewReader(fix[12+l:]), nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.Errors != st.Records || st.RIBEntries != 0 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestContextAndCallbackErrors(t *testing.T) {
	fix := readFixture(t, updatesFixture)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ReadUpdates(ctx, bytes.NewReader(fix), nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx: err = %v", err)
	}
	stop := errors.New("stop")
	st, err := ReadUpdates(context.Background(), bytes.NewReader(fix), func(Update) error { return stop }, nil)
	if !errors.Is(err, stop) || st.Records != 1 {
		t.Fatalf("callback error: err = %v, stats %+v", err, st)
	}
}

func TestCallbackPanicPropagates(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("a callback panic was swallowed")
		}
	}()
	fix := readFixture(t, updatesFixture)
	_, _ = ReadUpdates(context.Background(), bytes.NewReader(fix), func(Update) error { panic("boom") }, nil)
}

// tableDumpV1 is one TABLE_DUMP (v1) IPv4 record (RFC 6396 §4.2).
func tableDumpV1(t testing.TB, ts uint32, prefix netip.Prefix, peer netip.Addr, peerAS uint16, attrs ...bgp.PathAttributeInterface) []byte {
	t.Helper()
	var ab []byte
	for _, a := range attrs {
		b, err := a.Serialize()
		if err != nil {
			t.Fatal(err)
		}
		ab = append(ab, b...)
	}
	body := []byte{0, 0, 0, 1} // view 0, sequence 1
	body = append(body, prefix.Addr().AsSlice()...)
	body = append(body, byte(prefix.Bits()), 1, 0, 0, 0, 0) //nolint:gosec // prefix length <= 128; then status, originated time
	body = append(body, peer.AsSlice()...)
	body = binary.BigEndian.AppendUint16(body, peerAS)
	body = binary.BigEndian.AppendUint16(body, uint16(len(ab))) //nolint:gosec // test attributes are small
	body = append(body, ab...)
	hdr := make([]byte, 12)
	binary.BigEndian.PutUint32(hdr[0:4], ts)
	binary.BigEndian.PutUint16(hdr[4:6], uint16(gmrt.TABLE_DUMP))
	binary.BigEndian.PutUint16(hdr[6:8], 1)                  // AFI IPv4
	binary.BigEndian.PutUint32(hdr[8:12], uint32(len(body))) //nolint:gosec // small
	return append(hdr, body...)
}

func TestReadRIBTableDumpV1(t *testing.T) {
	asPath := func(as ...uint16) bgp.PathAttributeInterface {
		return bgp.NewPathAttributeAsPath([]bgp.AsPathParamInterface{bgp.NewAsPathParam(bgp.BGP_ASPATH_ATTR_TYPE_SEQ, as)})
	}
	peer := netip.MustParseAddr("192.0.2.7")
	recs := cat(
		tableDumpV1(t, 1203870000, netip.MustParsePrefix("208.65.152.0/22"), peer, 3491,
			bgp.NewPathAttributeOrigin(0), asPath(3491, 36561), bgp.NewPathAttributeNextHop("192.0.2.7")),
		tableDumpV1(t, 1203870000, netip.MustParsePrefix("198.51.100.0/24"), peer, 3491,
			bgp.NewPathAttributeOrigin(0), asPath(3491, bgp.AS_TRANS), bgp.NewPathAttributeNextHop("192.0.2.7"),
			bgp.NewPathAttributeAs4Path([]*bgp.As4PathParam{bgp.NewAs4PathParam(bgp.BGP_ASPATH_ATTR_TYPE_SEQ, []uint32{4200000001})})),
	)
	// A truncated record (attribute length past the end) is an error, and
	// decoding goes on.
	bad := tableDumpV1(t, 1203870000, netip.MustParsePrefix("203.0.113.0/24"), peer, 3491, asPath(3491, 64500))
	binary.BigEndian.PutUint16(bad[12+20:], 200) // attribute length, after the 20 fixed IPv4 bytes
	recs = cat(recs, bad)
	var got []RIBEntry
	st, err := ReadRIB(context.Background(), bytes.NewReader(recs), func(e RIBEntry) error {
		got = append(got, e)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []RIBEntry{
		{T: 1203870000, Peer: PeerKey{Addr: peer, ASN: 3491}, Prefix: netip.MustParsePrefix("208.65.152.0/22"), Origin: 36561},
		{T: 1203870000, Peer: PeerKey{Addr: peer, ASN: 3491}, Prefix: netip.MustParsePrefix("198.51.100.0/24"), Origin: 4200000001},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("entries = %+v, want %+v", got, want)
	}
	if st.Errors != 1 {
		t.Fatalf("errors = %d, want 1 (the record whose attribute length is past its end)", st.Errors)
	}
}

func TestPathCallbacks(t *testing.T) {
	m := bgp.NewBGPUpdateMessage([]*bgp.IPAddrPrefix{bgp.NewIPAddrPrefix(24, "203.0.113.0")}, []bgp.PathAttributeInterface{
		bgp.NewPathAttributeOrigin(0), as4Path(bgp.NewAs4PathParam(bgp.BGP_ASPATH_ATTR_TYPE_SEQ, []uint32{64500, 6939, 10297})),
		bgp.NewPathAttributeNextHop("192.0.2.1"),
	}, []*bgp.IPAddrPrefix{bgp.NewIPAddrPrefix(24, "205.251.192.0")})
	var got [][]uint32
	_, err := ReadUpdatesPaths(context.Background(), bytes.NewReader(updateRecord(t, 1, gmrt.MESSAGE_AS4, 64500, m)),
		func(u Update, path []uint32) error {
			got = append(got, slices.Clone(path))
			return nil
		}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != nil || !slices.Equal(got[1], []uint32{64500, 6939, 10297}) {
		t.Fatalf("paths = %v, want [nil (withdrawal) [64500 6939 10297]]", got)
	}

	rec := tableDumpV1(t, 1, netip.MustParsePrefix("208.65.153.0/24"), netip.MustParseAddr("192.0.2.7"), 3491,
		bgp.NewPathAttributeAsPath([]bgp.AsPathParamInterface{bgp.NewAsPathParam(bgp.BGP_ASPATH_ATTR_TYPE_SEQ, []uint16{3491, 17557})}))
	var rp [][]uint32
	if _, err := ReadRIBPaths(context.Background(), bytes.NewReader(rec), func(_ RIBEntry, path []uint32) error {
		rp = append(rp, slices.Clone(path))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(rp) != 1 || !slices.Equal(rp[0], []uint32{3491, 17557}) {
		t.Fatalf("RIB paths = %v, want [[3491 17557]]", rp)
	}
}

// TestTwoBytePathMisparse: a 2-byte session's AS_PATH whose bytes also parse
// as 4-byte segments. SEQ{7160 43894} SEQ{36561} is 02 02 1bf8 ab76 02 01
// 8ed1, which also reads as one 4-byte SEQ{469281654 33656529}; GoBGP tries
// 4 bytes first. Seen in route-views2 2008 data (origins such as 469281654).
func TestTwoBytePathMisparse(t *testing.T) {
	seq := func(as ...uint16) bgp.AsPathParamInterface {
		return bgp.NewAsPathParam(bgp.BGP_ASPATH_ATTR_TYPE_SEQ, as)
	}
	set := func(as ...uint16) bgp.AsPathParamInterface {
		return bgp.NewAsPathParam(bgp.BGP_ASPATH_ATTR_TYPE_SET, as)
	}
	pfx := netip.MustParsePrefix("208.65.153.0/24")
	for _, tc := range []struct {
		name   string
		segs   []bgp.AsPathParamInterface
		origin uint32
		path   []uint32
	}{
		{"seq seq", []bgp.AsPathParamInterface{seq(7160, 43894), seq(36561)}, 36561, []uint32{7160, 43894, 36561}},
		{"seq set", []bgp.AsPathParamInterface{seq(7018, 3356), set(17557)}, ASSetOrigin, []uint32{7018, 3356, 17557}},
		{"plain", []bgp.AsPathParamInterface{seq(3491, 17557)}, 17557, []uint32{3491, 17557}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attrs := func() []bgp.PathAttributeInterface {
				return []bgp.PathAttributeInterface{bgp.NewPathAttributeOrigin(0), bgp.NewPathAttributeAsPath(tc.segs),
					bgp.NewPathAttributeNextHop("192.0.2.1")}
			}
			m := bgp.NewBGPUpdateMessage(nil, attrs(), []*bgp.IPAddrPrefix{bgp.NewIPAddrPrefix(24, "208.65.153.0")})
			var got []Update
			var paths [][]uint32
			st, err := ReadUpdatesPaths(context.Background(), bytes.NewReader(updateRecord(t, 1, gmrt.MESSAGE, 3491, m)),
				func(u Update, path []uint32) error {
					got, paths = append(got, u), append(paths, slices.Clone(path))
					return nil
				}, nil)
			if err != nil || st.Errors != 0 || len(got) != 1 || got[0].Origin != tc.origin || !slices.Equal(paths[0], tc.path) {
				t.Fatalf("update: err %v, stats %+v, updates %+v, paths %v; want origin %d path %v", err, st, got, paths, tc.origin, tc.path)
			}

			rec := tableDumpV1(t, 1, pfx, netip.MustParseAddr("192.0.2.7"), 3491, attrs()...)
			var rib []RIBEntry
			var rp [][]uint32
			st, err = ReadRIBPaths(context.Background(), bytes.NewReader(rec), func(e RIBEntry, path []uint32) error {
				rib, rp = append(rib, e), append(rp, slices.Clone(path))
				return nil
			})
			if err != nil || st.Errors != 0 || len(rib) != 1 || rib[0].Origin != tc.origin || !slices.Equal(rp[0], tc.path) {
				t.Fatalf("TABLE_DUMP: err %v, stats %+v, entries %+v, paths %v; want origin %d path %v", err, st, rib, rp, tc.origin, tc.path)
			}
		})
	}

	// The same bytes in a 4-byte session (MESSAGE_AS4) are 4-byte: unchanged.
	raw := []bgp.AsPathParamInterface{bgp.NewAs4PathParam(bgp.BGP_ASPATH_ATTR_TYPE_SEQ, []uint32{469281654, 33656529})}
	m := bgp.NewBGPUpdateMessage(nil, []bgp.PathAttributeInterface{bgp.NewPathAttributeOrigin(0),
		bgp.NewPathAttributeAsPath(raw), bgp.NewPathAttributeNextHop("192.0.2.1")},
		[]*bgp.IPAddrPrefix{bgp.NewIPAddrPrefix(24, "208.65.153.0")})
	ups, _, st := collectUpdates(t, updateRecord(t, 1, gmrt.MESSAGE_AS4, 3491, m))
	if st.Errors != 0 || len(ups) != 1 || ups[0].Origin != 33656529 {
		t.Fatalf("AS4 session: stats %+v, updates %+v, want origin 33656529", st, ups)
	}

	// A 2-byte session whose path is valid only as 4-byte segments is
	// malformed: counted as an error, and decoding goes on.
	bad := bgp.NewBGPUpdateMessage(nil, []bgp.PathAttributeInterface{bgp.NewPathAttributeOrigin(0),
		bgp.NewPathAttributeAsPath([]bgp.AsPathParamInterface{bgp.NewAs4PathParam(bgp.BGP_ASPATH_ATTR_TYPE_SEQ, []uint32{100})}),
		bgp.NewPathAttributeNextHop("192.0.2.1")}, []*bgp.IPAddrPrefix{bgp.NewIPAddrPrefix(24, "208.65.153.0")})
	good := bgp.NewBGPUpdateMessage(nil, []bgp.PathAttributeInterface{bgp.NewPathAttributeOrigin(0),
		bgp.NewPathAttributeAsPath([]bgp.AsPathParamInterface{seq(3491, 36561)}), bgp.NewPathAttributeNextHop("192.0.2.1")},
		[]*bgp.IPAddrPrefix{bgp.NewIPAddrPrefix(24, "208.65.152.0")})
	ups, _, st = collectUpdates(t, cat(updateRecord(t, 1, gmrt.MESSAGE, 3491, bad), updateRecord(t, 2, gmrt.MESSAGE, 3491, good)))
	if st.Errors != 1 || len(ups) != 1 || ups[0].Origin != 36561 {
		t.Fatalf("malformed 2-byte path: stats %+v, updates %+v, want 1 error then origin 36561", st, ups)
	}
}
