package mrt

import (
	"context"
	"io"

	gmrt "github.com/osrg/gobgp/v3/pkg/packet/mrt"
)

// ReadRIB decodes a TABLE_DUMP_V2 table dump: the PEER_INDEX_TABLE first,
// then RIB_IPV4_UNICAST / RIB_IPV6_UNICAST records and their ADDPATH
// variants. onEntry is called once per (prefix, peer path) with T set to the
// dump timestamp. For ADDPATH records every path is emitted; the path
// identifier is dropped, so add-path is not modelled further (a peer may
// then appear more than once for a prefix).
//
// A RIB record before the PEER_INDEX_TABLE, or an entry whose peer index is
// out of range, counts as an error. Multicast, generic and geo-peer
// subtypes and other MRT types are counted as Skipped.
func ReadRIB(ctx context.Context, r io.Reader, onEntry func(RIBEntry) error) (Stats, error) {
	d := &ribDecoder{}
	emit := func(st *Stats) error {
		for _, e := range d.entries {
			st.RIBEntries++
			if onEntry != nil {
				if err := onEntry(e); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return loop(ctx, r, d.decode, emit)
}

type ribDecoder struct {
	peers   []PeerKey
	entries []RIBEntry
}

func (d *ribDecoder) decode(h *gmrt.MRTHeader, body []byte) outcome {
	d.entries = d.entries[:0]
	if h.Type != gmrt.TABLE_DUMPv2 {
		return skipped
	}
	switch gmrt.MRTSubTypeTableDumpv2(h.SubType) {
	case gmrt.PEER_INDEX_TABLE:
		msg, err := gmrt.ParseMRTBody(h, body)
		if err != nil {
			return bad
		}
		pit, ok := msg.Body.(*gmrt.PeerIndexTable)
		if !ok {
			return bad
		}
		peers := make([]PeerKey, 0, len(pit.Peers))
		for _, p := range pit.Peers {
			a, ok := addrFrom(p.IpAddress)
			if !ok {
				return bad
			}
			peers = append(peers, PeerKey{Addr: a, ASN: p.AS})
		}
		d.peers = peers
		return ignored
	case gmrt.RIB_IPV4_UNICAST, gmrt.RIB_IPV6_UNICAST,
		gmrt.RIB_IPV4_UNICAST_ADDPATH, gmrt.RIB_IPV6_UNICAST_ADDPATH:
		if d.peers == nil {
			return bad
		}
		sub := gmrt.MRTSubTypeTableDumpv2(h.SubType)
		maxBits := 32
		if sub == gmrt.RIB_IPV6_UNICAST || sub == gmrt.RIB_IPV6_UNICAST_ADDPATH {
			maxBits = 128
		}
		addPath := sub == gmrt.RIB_IPV4_UNICAST_ADDPATH || sub == gmrt.RIB_IPV6_UNICAST_ADDPATH
		if !validRIBBody(body, maxBits, addPath) {
			return bad // see precheck.go
		}
		msg, err := gmrt.ParseMRTBody(h, body)
		if err != nil {
			return bad
		}
		rib, ok := msg.Body.(*gmrt.Rib)
		if !ok {
			return bad
		}
		pfx, ok := prefixFrom(rib.Prefix)
		if !ok {
			return bad
		}
		for _, e := range rib.Entries {
			if int(e.PeerIndex) >= len(d.peers) {
				d.entries = d.entries[:0]
				return bad
			}
			origin, asSet := pathOrigin(e.PathAttributes)
			d.entries = append(d.entries, RIBEntry{
				T: h.Timestamp, Peer: d.peers[e.PeerIndex], Prefix: pfx, Origin: origin, ASSet: asSet,
			})
		}
		if len(d.entries) == 0 {
			return ignored
		}
		return decoded
	default:
		return skipped
	}
}
