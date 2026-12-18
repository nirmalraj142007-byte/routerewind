package mrt

import (
	"encoding/binary"
	"net/netip"

	"github.com/osrg/gobgp/v3/pkg/packet/bgp"
	gmrt "github.com/osrg/gobgp/v3/pkg/packet/mrt"
)

// TABLE_DUMP (version 1) records, RFC 6396 §4.2: the table dump format
// route-views2 wrote before TABLE_DUMP_V2 (its RIBs up to early 2008).
// GoBGP does not decode them. Each record is one (prefix, peer) entry; the
// subtype is the AFI (1 IPv4, 2 IPv6):
//
//	view 2, sequence 2, prefix 4|16, prefix length 1, status 1,
//	originated time 4, peer address 4|16, peer AS 2, attribute length 2,
//	attributes.
//
// The peer AS is 2 bytes and so is the AS_PATH (the format predates 4-byte
// ASNs), so a 4-byte origin appears as AS_TRANS with an AS4_PATH; pathOrigin
// handles both. Only AS_PATH and AS4_PATH are decoded (by GoBGP); the other
// attributes are only bounds-checked.

const (
	afiIPv4 = 1
	afiIPv6 = 2
)

func (d *ribDecoder) decodeTableDump(h *gmrt.MRTHeader, body []byte) outcome {
	alen := 4
	switch h.SubType {
	case afiIPv4:
	case afiIPv6:
		alen = 16
	default:
		return skipped
	}
	// view, sequence, prefix, length, status, originated, peer, peer AS, attr length
	fixed := 2 + 2 + alen + 1 + 1 + 4 + alen + 2 + 2
	if len(body) < fixed {
		return bad
	}
	b := body[4:]
	addr, ok := netip.AddrFromSlice(b[:alen])
	if !ok {
		return bad
	}
	bits := int(b[alen])
	if bits > addr.BitLen() {
		return bad
	}
	pfx, err := addr.Prefix(bits)
	if err != nil {
		return bad
	}
	b = b[alen+2+4:] // length, status, originated time
	peerAddr, ok := netip.AddrFromSlice(b[:alen])
	if !ok {
		return bad
	}
	peerAddr = peerAddr.Unmap()
	b = b[alen:]
	peerAS := uint32(binary.BigEndian.Uint16(b[:2]))
	al := int(binary.BigEndian.Uint16(b[2:4]))
	b = b[4:]
	if len(b) != al || !validAttrs(b) {
		return bad
	}
	attrs, ok := asPathAttrs(b)
	if !ok || !as2Path(attrs) { // TABLE_DUMP paths are 2-byte (RFC 6396 §4.2)
		return bad
	}
	origin, asSet := pathOrigin(attrs)
	d.entries = append(d.entries, RIBEntry{
		T: h.Timestamp, Peer: PeerKey{Addr: peerAddr, ASN: peerAS}, Prefix: pfx, Origin: origin, ASSet: asSet,
	})
	d.addPath(attrs)
	return decoded
}

// asPathAttrs decodes the AS_PATH and AS4_PATH attributes of b, a sequence
// of attribute TLVs already checked by validAttrs.
func asPathAttrs(b []byte) ([]bgp.PathAttributeInterface, bool) {
	var out []bgp.PathAttributeInterface
	for len(b) > 0 {
		hdr, n := 3, int(b[2])
		if b[0]&0x10 != 0 {
			hdr, n = 4, int(binary.BigEndian.Uint16(b[2:4]))
		}
		tlv := b[:hdr+n]
		b = b[hdr+n:]
		if t := bgp.BGPAttrType(tlv[1]); t != bgp.BGP_ATTR_TYPE_AS_PATH && t != bgp.BGP_ATTR_TYPE_AS4_PATH {
			continue
		}
		a, err := bgp.GetPathAttribute(tlv)
		if err != nil {
			return nil, false
		}
		if err := a.DecodeFromBytes(tlv); err != nil {
			return nil, false
		}
		out = append(out, a)
	}
	return out, true
}
