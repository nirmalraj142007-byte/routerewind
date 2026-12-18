package mrt

import (
	"context"
	"io"

	"github.com/osrg/gobgp/v3/pkg/packet/bgp"
	gmrt "github.com/osrg/gobgp/v3/pkg/packet/mrt"
)

// ReadRIB decodes a TABLE_DUMP_V2 table dump: the PEER_INDEX_TABLE first,
// then RIB_IPV4_UNICAST / RIB_IPV6_UNICAST records and their ADDPATH
// variants, or a TABLE_DUMP (version 1) dump of one-entry records
// (tabledump.go). onEntry is called once per (prefix, peer path) with T set
// to the dump timestamp. For ADDPATH records every path is emitted; the path
// identifier is dropped, so add-path is not modelled further (a peer may
// then appear more than once for a prefix).
//
// A RIB record before the PEER_INDEX_TABLE, or an entry whose peer index is
// out of range, counts as an error. Multicast, generic and geo-peer
// subtypes and other MRT types are counted as Skipped.
func ReadRIB(ctx context.Context, r io.Reader, onEntry func(RIBEntry) error) (Stats, error) {
	var on func(RIBEntry, []uint32) error
	if onEntry != nil {
		on = func(e RIBEntry, _ []uint32) error { return onEntry(e) }
	}
	return readRIB(ctx, r, false, on)
}

// ReadRIBPaths is ReadRIB that also hands onEntry the entry's AS path: every
// ASN of its AS_PATH and AS4_PATH segments, in no promised order. The slice
// is valid only during the call.
func ReadRIBPaths(ctx context.Context, r io.Reader, onEntry func(RIBEntry, []uint32) error) (Stats, error) {
	return readRIB(ctx, r, true, onEntry)
}

func readRIB(ctx context.Context, r io.Reader, withPath bool, onEntry func(RIBEntry, []uint32) error) (Stats, error) {
	d := &ribDecoder{withPath: withPath}
	emit := func(st *Stats) error {
		for i, e := range d.entries {
			st.RIBEntries++
			if onEntry != nil {
				var path []uint32
				if withPath {
					path = d.paths[d.pathOff[i]:d.pathOff[i+1]]
				}
				if err := onEntry(e, path); err != nil {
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

	withPath bool
	paths    []uint32 // entry i's path is paths[pathOff[i]:pathOff[i+1]] (withPath only)
	pathOff  []int
}

// addPath records the path of the entry just appended (withPath only).
func (d *ribDecoder) addPath(attrs []bgp.PathAttributeInterface) {
	if !d.withPath {
		return
	}
	if len(d.pathOff) == 0 {
		d.pathOff = append(d.pathOff, 0)
	}
	d.paths = appendPathASNs(d.paths, attrs)
	d.pathOff = append(d.pathOff, len(d.paths))
}

func (d *ribDecoder) decode(h *gmrt.MRTHeader, body []byte) outcome {
	d.entries = d.entries[:0]
	d.paths, d.pathOff = d.paths[:0], d.pathOff[:0]
	if h.Type == gmrt.TABLE_DUMP {
		return d.decodeTableDump(h, body) // tabledump.go
	}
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
				d.paths, d.pathOff = d.paths[:0], d.pathOff[:0]
				return bad
			}
			origin, asSet := pathOrigin(e.PathAttributes)
			d.entries = append(d.entries, RIBEntry{
				T: h.Timestamp, Peer: d.peers[e.PeerIndex], Prefix: pfx, Origin: origin, ASSet: asSet,
			})
			d.addPath(e.PathAttributes)
		}
		if len(d.entries) == 0 {
			return ignored
		}
		return decoded
	default:
		return skipped
	}
}
