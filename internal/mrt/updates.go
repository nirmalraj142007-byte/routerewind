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
		_, bgpBytes, ok := splitBGP4MP(body, h.SubType == uint16(gmrt.MESSAGE_AS4))
		if !ok || !validBGPUpdate(bgpBytes, false) {
			return bad
		}
		msg, err := gmrt.ParseMRTBody(h, body)
		if err != nil {
			return bad
		}
		m, ok := msg.Body.(*gmrt.BGP4MPMessage)
		if !ok {
			return bad
		}
		peer, ok := peerKey(m.BGP4MPHeader)
		if !ok {
			return bad
		}
		return d.fromBGP(h.Timestamp, peer, m.BGPMessage, h.SubType == uint16(gmrt.MESSAGE))
	case gmrt.MESSAGE_ADDPATH, gmrt.MESSAGE_AS4_ADDPATH:
		// ParseMRTBody decodes add-path records without the add-path
		// option, which misreads the NLRI, so split the BGP4MP header here
		// and decode the BGP message with path identifiers enabled.
		peer, bgpBytes, ok := splitBGP4MP(body, h.SubType == uint16(gmrt.MESSAGE_AS4_ADDPATH))
		if !ok || !validBGPUpdate(bgpBytes, true) {
			return bad
		}
		bm, err := bgp.ParseBGPMessage(bgpBytes, addPathOpt)
		if err != nil {
			return bad
		}
		return d.fromBGP(h.Timestamp, peer, bm, h.SubType == uint16(gmrt.MESSAGE_ADDPATH))
	default:
		// MESSAGE_LOCAL*: messages the collector sent, not routes it heard.
		return skipped
	}
}

// fromBGP collects one Update per prefix of a BGP UPDATE. as2 is set for a
// session with 2-byte ASNs (the non-AS4 BGP4MP subtypes): its AS_PATH is
// then decoded as 2-byte (as2Path).
func (d *updateDecoder) fromBGP(t uint32, peer PeerKey, m *bgp.BGPMessage, as2 bool) outcome {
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
