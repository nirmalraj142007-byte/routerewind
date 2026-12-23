package ingest

import (
	"encoding/binary"
	"net/netip"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
)

// An MRT encoder for the end-to-end test, written from RFC 6396 (MRT), 4271
// (BGP), 4760 (MP_REACH, MP_UNREACH), 6793 (AS4_PATH) and 8050 (add-path). It
// shares nothing with internal/mrt or GoBGP, so a mistake there is not undone
// by the same mistake here, and it can write what GoBGP's encoder does not:
// host bits set in a prefix, extended lengths, 2-byte sessions with AS4_PATH.

// wirePeer is a peer and what its session with the collector negotiated.
type wirePeer struct {
	key     mrt.PeerKey
	as2     bool // 2-byte ASNs: BGP4MP MESSAGE, not MESSAGE_AS4
	addPath bool // path identifiers: the *_ADDPATH subtypes
}

// wireMsg is one record of an update file: an UPDATE, or a session state
// change when state is set. announce4 and announce6 share origin.
type wireMsg struct {
	t                    uint32
	peer                 wirePeer
	withdraw4, withdraw6 []netip.Prefix
	announce4, announce6 []netip.Prefix
	origin               uint32 // mrt.ASSetOrigin: the path ends in an AS_SET
	state                bool
	oldState, newState   uint16

	et       bool // BGP4MP_ET: a microsecond field before the body
	extended bool // AS_PATH with the extended length flag
	twoSeqs  bool // AS_PATH as two AS_SEQUENCEs: in 2-byte ASNs it also parses, wrongly, as one of 4-byte ASNs
	noise    byte // host bits of the prefixes' last byte
}

const asTrans = 23456 // RFC 6793: stands for a 4-byte ASN in a 2-byte path

var be = binary.BigEndian

// decoded is what the decoder must make of m: withdrawals before
// announcements, one Update per prefix.
func (m wireMsg) decoded() (ups []mrt.Update, st *mrt.StateChange) {
	if m.state {
		return nil, &mrt.StateChange{T: m.t, Peer: m.peer.key, Old: m.oldState, New: m.newState}
	}
	for _, l := range [][]netip.Prefix{m.withdraw4, m.withdraw6} {
		for _, p := range l {
			ups = append(ups, mrt.Update{T: m.t, Peer: m.peer.key, Prefix: p, Withdraw: true})
		}
	}
	for _, l := range [][]netip.Prefix{m.announce6, m.announce4} {
		for _, p := range l {
			ups = append(ups, mrt.Update{T: m.t, Peer: m.peer.key, Prefix: p, Origin: m.origin, ASSet: m.origin == mrt.ASSetOrigin})
		}
	}
	return ups, nil
}

// encode returns m as an MRT record.
func (m wireMsg) encode() []byte {
	// BGP4MP header: peer AS, local AS, interface, family, addresses.
	var b []byte
	if m.et {
		b = be.AppendUint32(b, 123_456)
	}
	local := netip.MustParseAddr(collectorIP)
	afi := uint16(1)
	if m.peer.key.Addr.Is6() {
		local, afi = netip.MustParseAddr("2001:db8::ffff"), 2
	}
	if m.peer.as2 {
		b = be.AppendUint16(b, uint16(m.peer.key.ASN)) //nolint:gosec // a 2-byte peer has a 2-byte ASN
		b = be.AppendUint16(b, collectorAS)
	} else {
		b = be.AppendUint32(b, m.peer.key.ASN)
		b = be.AppendUint32(b, collectorAS)
	}
	b = be.AppendUint16(b, 0)
	b = be.AppendUint16(b, afi)
	b = append(b, m.peer.key.Addr.AsSlice()...)
	b = append(b, local.AsSlice()...)

	var subtype uint16
	switch {
	case m.state && m.peer.as2:
		subtype = 0
	case m.state:
		subtype = 5
	case m.peer.as2 && m.peer.addPath:
		subtype = 8
	case m.peer.addPath:
		subtype = 9
	case m.peer.as2:
		subtype = 1
	default:
		subtype = 4
	}
	if m.state {
		b = be.AppendUint16(b, m.oldState)
		b = be.AppendUint16(b, m.newState)
	} else {
		b = append(b, m.update()...)
	}
	typ := uint16(16)
	if m.et {
		typ = 17
	}
	return mrtRecord(m.t, typ, subtype, b)
}

func mrtRecord(t uint32, typ, subtype uint16, body []byte) []byte {
	b := be.AppendUint32(nil, t)
	b = be.AppendUint16(b, typ)
	b = be.AppendUint16(b, subtype)
	b = be.AppendUint32(b, uint32(len(body))) //nolint:gosec // small
	return append(b, body...)
}

// update is m's BGP UPDATE message.
func (m wireMsg) update() []byte {
	var attrs []byte
	if len(m.withdraw6) > 0 { // MP_UNREACH_NLRI: AFI 2, SAFI 1
		attrs = appendAttr(attrs, 0x80, 15, append([]byte{0, 2, 1}, m.nlri(m.withdraw6)...), false)
	}
	if len(m.announce4)+len(m.announce6) > 0 {
		attrs = appendAttr(attrs, 0x40, 1, []byte{0}, false) // ORIGIN IGP
		attrs = append(attrs, pathAttrBytes(m.peer.key.ASN, m.origin, m.peer.as2, m.extended, m.twoSeqs)...)
	}
	if len(m.announce4) > 0 {
		attrs = appendAttr(attrs, 0x40, 3, []byte{192, 0, 2, 254}, false) // NEXT_HOP
	}
	if len(m.announce6) > 0 { // MP_REACH_NLRI: AFI 2, SAFI 1, next hop, reserved
		v := append([]byte{0, 2, 1, 16}, nextHop6()...)
		attrs = appendAttr(attrs, 0x80, 14, append(append(v, 0), m.nlri(m.announce6)...), false)
	}
	withdrawn := m.nlri(m.withdraw4)

	body := be.AppendUint16(nil, uint16(len(withdrawn))) //nolint:gosec // small
	body = append(body, withdrawn...)
	body = be.AppendUint16(body, uint16(len(attrs))) //nolint:gosec // small
	body = append(body, attrs...)
	body = append(body, m.nlri(m.announce4)...)

	msg := make([]byte, 16, 19+len(body))
	for i := range msg {
		msg[i] = 0xff
	}
	msg = be.AppendUint16(msg, uint16(19+len(body))) //nolint:gosec // small
	msg = append(msg, 2)
	return append(msg, body...)
}

func nextHop6() []byte { return netip.MustParseAddr("2001:db8::fe").AsSlice() }

func (m wireMsg) nlri(ps []netip.Prefix) []byte {
	var b []byte
	for i, p := range ps {
		if m.peer.addPath {
			b = be.AppendUint32(b, uint32(i+1)) //nolint:gosec // small
		}
		b = appendPrefix(b, p, m.noise)
	}
	return b
}

// appendPrefix writes p's length and the bytes that hold it. The bits of the
// last byte past the length take noise's value: RFC 4271 §4.3 calls them
// irrelevant, and real speakers send them.
func appendPrefix(b []byte, p netip.Prefix, noise byte) []byte {
	b = append(b, byte(p.Bits())) //nolint:gosec // 0..128
	b = append(b, p.Addr().AsSlice()[:(p.Bits()+7)/8]...)
	if r := p.Bits() % 8; r != 0 {
		b[len(b)-1] |= noise & (0xff >> r)
	}
	return b
}

func appendAttr(b []byte, flags, typ byte, v []byte, extended bool) []byte {
	if extended || len(v) > 255 {
		b = append(b, flags|0x10, typ)
		b = be.AppendUint16(b, uint16(len(v))) //nolint:gosec // small
	} else {
		b = append(b, flags, typ, byte(len(v))) //nolint:gosec // at most 255
	}
	return append(b, v...)
}

// pathAttrBytes is the AS_PATH from peerAS to origin, and on a 2-byte session
// the AS4_PATH a path with a 4-byte ASN needs.
func pathAttrBytes(peerAS, origin uint32, as2, extended, twoSeqs bool) []byte {
	const seq, set = 2, 1
	segments := func(as2 bool) (v []byte, wide bool) {
		segment := func(typ byte, asns ...uint32) {
			v = append(v, typ, byte(len(asns))) //nolint:gosec // small
			for _, a := range asns {
				wide = wide || a > 0xffff
				switch {
				case !as2:
					v = be.AppendUint32(v, a)
				case a > 0xffff:
					v = be.AppendUint16(v, asTrans)
				default:
					v = be.AppendUint16(v, uint16(a)) //nolint:gosec // checked
				}
			}
		}
		switch {
		case origin == mrt.ASSetOrigin:
			segment(seq, peerAS)
			segment(set, 64498, 4200000001)
		case twoSeqs:
			segment(seq, peerAS, 64510)
			segment(seq, origin)
		default:
			segment(seq, peerAS, 64510, origin)
		}
		return v, wide
	}
	v, wide := segments(as2)
	b := appendAttr(nil, 0x40, 2, v, extended)
	if as2 && wide {
		v4, _ := segments(false)
		b = appendAttr(b, 0xc0, 17, v4, false)
	}
	return b
}

// encodeDump is a TABLE_DUMP_V2 dump at t: the peer index table, then one RIB
// record per prefix that has entries. origins[slot][i] is peers[slot]'s
// origin for prefixes[i], 0 for none.
func encodeDump(t uint32, peers []wirePeer, prefixes []netip.Prefix, origins [][]uint32) []byte {
	b := []byte{198, 51, 100, 1, 0, 0}         // collector id, empty view name
	b = be.AppendUint16(b, uint16(len(peers))) //nolint:gosec // small
	for _, p := range peers {
		typ := byte(2) // 4-byte ASN
		if p.key.Addr.Is6() {
			typ |= 1
		}
		b = append(b, typ, 192, 0, 2, 1)
		b = append(b, p.key.Addr.AsSlice()...)
		b = be.AppendUint32(b, p.key.ASN)
	}
	out := mrtRecord(t, 13, 1, b)
	for i, p := range prefixes {
		var entries []byte
		n := uint16(0)
		for slot, peer := range peers {
			o := origins[slot][i]
			if o == 0 {
				continue
			}
			attrs := appendAttr(nil, 0x40, 1, []byte{0}, false)
			attrs = append(attrs, pathAttrBytes(peer.key.ASN, o, false, false, false)...)
			if p.Addr().Is4() {
				attrs = appendAttr(attrs, 0x40, 3, []byte{192, 0, 2, 254}, false)
			} else { // RFC 6396 §4.3.4: only the next hop
				attrs = appendAttr(attrs, 0x80, 14, append([]byte{16}, nextHop6()...), false)
			}
			entries = be.AppendUint16(entries, uint16(slot))       //nolint:gosec // small
			entries = be.AppendUint32(entries, t-100)              // originated
			entries = be.AppendUint16(entries, uint16(len(attrs))) //nolint:gosec // small
			entries = append(entries, attrs...)
			n++
		}
		if n == 0 {
			continue
		}
		rec := be.AppendUint32(nil, uint32(i)) //nolint:gosec // small
		rec = appendPrefix(rec, p, 0)
		rec = be.AppendUint16(rec, n)
		rec = append(rec, entries...)
		subtype := uint16(2)
		if p.Addr().Is6() {
			subtype = 4
		}
		out = append(out, mrtRecord(t, 13, subtype, rec)...)
	}
	return out
}
