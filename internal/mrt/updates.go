package mrt

import (
	"context"
	"encoding/binary"
	"io"
	"net/netip"

	"github.com/osrg/gobgp/v3/pkg/packet/bgp"
	gmrt "github.com/osrg/gobgp/v3/pkg/packet/mrt"
)

// addPathOpt makes GoBGP read a 4-byte path identifier before each unicast
// NLRI (RFC 8050 BGP4MP_*_ADDPATH records).
var addPathOpt = &bgp.MarshallingOption{AddPath: map[bgp.RouteFamily]bgp.BGPAddPathMode{
	bgp.RF_IPv4_UC: bgp.BGP_ADD_PATH_BOTH,
	bgp.RF_IPv6_UC: bgp.BGP_ADD_PATH_BOTH,
}}

// ReadUpdates decodes a BGP4MP / BGP4MP_ET update stream. onUpdate is called
// once per prefix (announced or withdrawn, IPv4 NLRI and MP_REACH /
// MP_UNREACH unicast), onState once per session state change. Either
// callback may be nil. A callback error stops decoding and is returned
// wrapped.
//
// Messages the collector itself sent (MESSAGE_LOCAL variants) and other MRT
// types are counted as Skipped. Add-path records are decoded with their path
// identifiers, which are then dropped: add-path is not modelled further.
func ReadUpdates(ctx context.Context, r io.Reader, onUpdate func(Update) error, onState func(StateChange) error) (Stats, error) {
	var on func(Update, []uint32) error
	if onUpdate != nil {
		on = func(u Update, _ []uint32) error { return onUpdate(u) }
	}
	return readUpdates(ctx, r, false, on, onState)
}

// ReadUpdatesPaths is ReadUpdates that also hands onUpdate the AS path of an
// announcement (nil for a withdrawal): every ASN of its AS_PATH and AS4_PATH
// segments, in no promised order. The slice is reused: it is valid only
// during the call.
func ReadUpdatesPaths(ctx context.Context, r io.Reader, onUpdate func(Update, []uint32) error, onState func(StateChange) error) (Stats, error) {
	return readUpdates(ctx, r, true, onUpdate, onState)
}

func readUpdates(ctx context.Context, r io.Reader, withPath bool, onUpdate func(Update, []uint32) error, onState func(StateChange) error) (Stats, error) {
	d := &updateDecoder{withPath: withPath}
	emit := func(st *Stats) error {
		if d.state != nil {
			st.StateChanges++
			if onState != nil {
				if err := onState(*d.state); err != nil {
					return err
				}
			}
			return nil
		}
		for _, u := range d.ups {
			if u.Withdraw {
				st.Withdrawals++
			} else {
				st.Updates++
			}
			if onUpdate != nil {
				var path []uint32
				if !u.Withdraw {
					path = d.path
				}
				if err := onUpdate(u, path); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return loop(ctx, r, d.decode, emit)
}

type updateDecoder struct {
	ups   []Update
	state *StateChange
	sc    StateChange

	withPath bool
	path     []uint32 // the announcements' AS path (withPath only)

	msg []byte // splitPrefixes' scratch
}

func (d *updateDecoder) decode(h *gmrt.MRTHeader, body []byte) outcome {
	d.ups = d.ups[:0]
	d.state = nil
	switch h.Type {
	case gmrt.BGP4MP:
	case gmrt.BGP4MP_ET:
		// Extended timestamp: a 4-byte microsecond field precedes the
		// BGP4MP body and is counted in the length. GoBGP's ParseMRTBody
		// does not accept BGP4MP_ET, so strip it and decode as BGP4MP.
		if len(body) < 4 {
			return bad
		}
		body = body[4:]
		hh := *h
		hh.Type = gmrt.BGP4MP
		hh.Len -= 4
		h = &hh
	default:
		return skipped
	}

	switch gmrt.MRTSubTypeBGP4MP(h.SubType) {
	case gmrt.STATE_CHANGE, gmrt.STATE_CHANGE_AS4:
		msg, err := gmrt.ParseMRTBody(h, body)
		if err != nil {
			return bad
		}
		sc, ok := msg.Body.(*gmrt.BGP4MPStateChange)
		if !ok {
			return bad
		}
		peer, ok := peerKey(sc.BGP4MPHeader)
		if !ok {
			return bad
		}
		d.sc = StateChange{T: h.Timestamp, Peer: peer, Old: uint16(sc.OldState), New: uint16(sc.NewState)}
		d.state = &d.sc
		return decoded
	case gmrt.MESSAGE, gmrt.MESSAGE_AS4:
		return d.message(h.Timestamp, body, h.SubType == uint16(gmrt.MESSAGE_AS4), false)
	case gmrt.MESSAGE_ADDPATH, gmrt.MESSAGE_AS4_ADDPATH:
		return d.message(h.Timestamp, body, h.SubType == uint16(gmrt.MESSAGE_AS4_ADDPATH), true)
	default:
		// MESSAGE_LOCAL*: messages the collector sent, not routes it heard.
		return skipped
	}
}

// message decodes a BGP4MP message record. The BGP4MP header is split off here
// rather than by GoBGP's ParseMRTBody, which decodes add-path records without
// the add-path option and so misreads their NLRI.
func (d *updateDecoder) message(t uint32, body []byte, as4, addPath bool) outcome {
	peer, raw, ok := splitBGP4MP(body, as4)
	if !ok || !validBGPUpdate(raw, addPath) {
		return bad
	}
	raw, withdrawn, nlri := d.splitPrefixes(raw)
	var opts []*bgp.MarshallingOption
	if addPath {
		opts = append(opts, addPathOpt)
	}
	m, err := bgp.ParseBGPMessage(raw, opts...)
	if err != nil {
		return bad
	}
	return d.fromBGP(t, peer, m, !as4, addPath, withdrawn, nlri)
}

// splitPrefixes takes the withdrawn routes and the NLRI (IPv4, in the
// message's own sections) out of an UPDATE that validBGPUpdate accepted, so
// that they are read where they are instead of through two heap objects each
// in GoBGP. It returns a copy of the message with those sections empty.
//
// GoBGP decodes the rest the same without them: validBGPUpdate has already
// made every check it makes on them, and the attributes' decoding looks at the
// bytes after them in one case only (a PREFIX_SID, for the labels of a
// labelled MP_REACH or MP_UNREACH). A message with an MP attribute is therefore
// left whole, as is one that is not an UPDATE or has no such prefixes.
func (d *updateDecoder) splitPrefixes(m []byte) (rest, withdrawn, nlri []byte) {
	const hdrLen = 19
	if m[18] != bgp.BGP_MSG_UPDATE {
		return m, nil, nil
	}
	b := m[hdrLen:binary.BigEndian.Uint16(m[16:18])]
	n := binary.BigEndian.Uint16(b)
	withdrawn, b = b[2:2+n], b[2+n:]
	n = binary.BigEndian.Uint16(b)
	attrs, nlri := b[:2+n], b[2+n:]
	if len(withdrawn)+len(nlri) == 0 || hasMPAttr(attrs[2:]) {
		return m, nil, nil
	}
	d.msg = append(append(append(d.msg[:0], m[:hdrLen]...), 0, 0), attrs...)
	binary.BigEndian.PutUint16(d.msg[16:18], uint16(len(d.msg))) //nolint:gosec // no longer than m
	return d.msg, withdrawn, nlri
}

// hasMPAttr reports whether valid path attributes include MP_REACH_NLRI or
// MP_UNREACH_NLRI.
func hasMPAttr(b []byte) bool {
	for len(b) > 0 {
		if t := bgp.BGPAttrType(b[1]); t == bgp.BGP_ATTR_TYPE_MP_REACH_NLRI || t == bgp.BGP_ATTR_TYPE_MP_UNREACH_NLRI {
			return true
		}
		if b[0]&0x10 != 0 { // extended length
			b = b[4+int(binary.BigEndian.Uint16(b[2:4])):]
		} else {
			b = b[3+int(b[2]):]
		}
	}
	return false
}

// eachPrefix calls f for every IPv4 prefix of a section that validPrefixes
// accepted. Host bits are cleared.
func eachPrefix(b []byte, addPath bool, f func(netip.Prefix)) {
	for len(b) > 0 {
		if addPath {
			b = b[4:] // path identifier
		}
		bits := int(b[0])
		n := 1 + (bits+7)/8
		var a [4]byte
		copy(a[:], b[1:n])
		f(netip.PrefixFrom(netip.AddrFrom4(a), bits).Masked())
		b = b[n:]
	}
}

// fromBGP collects one Update per prefix of a BGP UPDATE, whose IPv4
// withdrawn routes and NLRI are in m or were split off it (splitPrefixes).
// as2 is set for a session with 2-byte ASNs (the non-AS4 BGP4MP subtypes): its
// AS_PATH is then decoded as 2-byte (as2Path).
func (d *updateDecoder) fromBGP(t uint32, peer PeerKey, m *bgp.BGPMessage, as2, addPath bool, withdrawn, nlri []byte) outcome {
	if m == nil {
		return bad
	}
	u, ok := m.Body.(*bgp.BGPUpdate)
	if !ok {
		return ignored // OPEN, KEEPALIVE, NOTIFICATION, ROUTE-REFRESH
	}
	for _, a := range u.PathAttributes {
		// An unrecognized well-known attribute (optional bit clear) is an
		// UPDATE error that resets the session (RFC 4271 §6.3), so the
		// collector never accepted these routes. GoBGP v3 decodes it as
		// PathAttributeUnknown without an error (cf. CVE-2026-41642).
		if v, ok := a.(*bgp.PathAttributeUnknown); ok && v.Flags&bgp.BGP_ATTR_FLAG_OPTIONAL == 0 {
			return bad
		}
	}
	if as2 && !as2Path(u.PathAttributes) {
		return bad
	}
	invalid := false
	eachPrefix(withdrawn, addPath, func(p netip.Prefix) {
		d.ups = append(d.ups, Update{T: t, Peer: peer, Prefix: p, Withdraw: true})
	})
	for _, w := range u.WithdrawnRoutes {
		if pfx, ok := prefixFrom(w); ok {
			d.ups = append(d.ups, Update{T: t, Peer: peer, Prefix: pfx, Withdraw: true})
		} else {
			invalid = true
		}
	}
	origin, asSet := pathOrigin(u.PathAttributes)
	if d.withPath {
		d.path = appendPathASNs(d.path[:0], u.PathAttributes)
	}
	announce := func(p bgp.AddrPrefixInterface) {
		if pfx, ok := prefixFrom(p); ok {
			d.ups = append(d.ups, Update{T: t, Peer: peer, Prefix: pfx, Origin: origin, ASSet: asSet})
		} else {
			invalid = true
		}
	}
	// Withdrawals first (IPv4 withdrawn routes, then MP_UNREACH), then
	// announcements (MP_REACH, then IPv4 NLRI), as a BGP speaker applies them.
	for _, a := range u.PathAttributes {
		if v, ok := a.(*bgp.PathAttributeMpUnreachNLRI); ok && v.SAFI == bgp.SAFI_UNICAST {
			for _, p := range v.Value {
				if pfx, ok := prefixFrom(p); ok {
					d.ups = append(d.ups, Update{T: t, Peer: peer, Prefix: pfx, Withdraw: true})
				} else {
					invalid = true
				}
			}
		}
	}
	for _, a := range u.PathAttributes {
		if v, ok := a.(*bgp.PathAttributeMpReachNLRI); ok && v.SAFI == bgp.SAFI_UNICAST {
			for _, p := range v.Value {
				announce(p)
			}
		}
	}
	eachPrefix(nlri, addPath, func(p netip.Prefix) {
		d.ups = append(d.ups, Update{T: t, Peer: peer, Prefix: p, Origin: origin, ASSet: asSet})
	})
	for _, p := range u.NLRI {
		announce(p)
	}
	if invalid {
		d.ups = d.ups[:0]
		return bad
	}
	if len(d.ups) == 0 {
		return ignored // End-of-RIB marker or an UPDATE with no unicast NLRI
	}
	return decoded
}

func peerKey(h *gmrt.BGP4MPHeader) (PeerKey, bool) {
	if h == nil {
		return PeerKey{}, false
	}
	a, ok := addrFrom(h.PeerIpAddress)
	if !ok {
		return PeerKey{}, false
	}
	return PeerKey{Addr: a, ASN: h.PeerAS}, true
}

// splitBGP4MP parses the BGP4MP message header (RFC 6396 §4.4.2/4.4.3) and
// returns the peer and the BGP message bytes that follow it.
func splitBGP4MP(b []byte, as4 bool) (PeerKey, []byte, bool) {
	var asn uint32
	if as4 {
		if len(b) < 8 {
			return PeerKey{}, nil, false
		}
		asn = binary.BigEndian.Uint32(b[:4])
		b = b[8:]
	} else {
		if len(b) < 4 {
			return PeerKey{}, nil, false
		}
		asn = uint32(binary.BigEndian.Uint16(b[:2]))
		b = b[4:]
	}
	if len(b) < 4 {
		return PeerKey{}, nil, false
	}
	afi := binary.BigEndian.Uint16(b[2:4])
	b = b[4:]
	var addr netip.Addr
	switch afi {
	case bgp.AFI_IP:
		if len(b) < 8 {
			return PeerKey{}, nil, false
		}
		addr = netip.AddrFrom4([4]byte(b[:4]))
		b = b[8:]
	case bgp.AFI_IP6:
		if len(b) < 32 {
			return PeerKey{}, nil, false
		}
		addr = netip.AddrFrom16([16]byte(b[:16])).Unmap()
		b = b[32:]
	default:
		return PeerKey{}, nil, false
	}
	return PeerKey{Addr: addr, ASN: asn}, b, true
}
