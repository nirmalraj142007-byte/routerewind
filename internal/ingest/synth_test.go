package ingest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"time"

	"github.com/osrg/gobgp/v3/pkg/packet/bgp"
	gmrt "github.com/osrg/gobgp/v3/pkg/packet/mrt"
	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
)

// memSource is a Source over MRT bytes held in memory. The bytes are real MRT,
// encoded with GoBGP, so a run decodes them as it decodes RouteViews files.
type memSource struct {
	files []FileRef
	data  map[string][]byte
}

func (s *memSource) add(f FileRef, b []byte) {
	if s.data == nil {
		s.data = make(map[string][]byte)
	}
	s.files = append(s.files, f)
	s.data[f.Name] = b
	SortFiles(s.files)
}

func (s *memSource) Files(_ context.Context, after, upTo time.Time) ([]FileRef, error) {
	var out []FileRef
	for _, f := range s.files {
		if f.Start.After(after) && f.Start.Before(upTo) {
			out = append(out, f)
		}
	}
	return out, nil
}

func (s *memSource) Open(_ context.Context, f FileRef) (io.ReadCloser, error) {
	b, ok := s.data[f.Name]
	if !ok {
		return nil, fmt.Errorf("memsource: no file %s", f.Name)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

const (
	collectorIP = "198.51.100.1"
	collectorAS = 6447
)

// synthPeers are the listed peers; synthUnlisted is a peer the reducer ignores.
var (
	synthPeers = []mrt.PeerKey{
		{Addr: netip.MustParseAddr("192.0.2.1"), ASN: 64501},
		{Addr: netip.MustParseAddr("192.0.2.2"), ASN: 64502},
		{Addr: netip.MustParseAddr("192.0.2.3"), ASN: 4200000003},
	}
	synthUnlisted = mrt.PeerKey{Addr: netip.MustParseAddr("192.0.2.9"), ASN: 64509}
	synthPrefixes = []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("10.1.0.0/16"), netip.MustParsePrefix("10.1.2.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("203.0.113.128/25"),
	}
	synthOrigins = []uint32{64496, 64497, 4200000000, mrt.ASSetOrigin}
	synthDay0    = time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC)
)

const (
	ribEvery = 12 * time.Hour
	updEvery = 6 * time.Hour
)

func allPeers() []mrt.PeerKey { return append(slices.Clone(synthPeers), synthUnlisted) }

func pathAttrs(peerAS, origin uint32) []bgp.PathAttributeInterface {
	var segs []bgp.AsPathParamInterface
	if origin == mrt.ASSetOrigin {
		segs = []bgp.AsPathParamInterface{
			bgp.NewAs4PathParam(bgp.BGP_ASPATH_ATTR_TYPE_SEQ, []uint32{peerAS}),
			bgp.NewAs4PathParam(bgp.BGP_ASPATH_ATTR_TYPE_SET, []uint32{64498, 64499}),
		}
	} else {
		segs = []bgp.AsPathParamInterface{bgp.NewAs4PathParam(bgp.BGP_ASPATH_ATTR_TYPE_SEQ, []uint32{peerAS, origin})}
	}
	return []bgp.PathAttributeInterface{
		bgp.NewPathAttributeOrigin(0),
		bgp.NewPathAttributeAsPath(segs),
		bgp.NewPathAttributeNextHop("192.0.2.254"),
	}
}

func addrPrefix(p netip.Prefix) *bgp.IPAddrPrefix {
	return bgp.NewIPAddrPrefix(uint8(p.Bits()), p.Addr().String()) //nolint:gosec // 0..32
}

func record(rt *rapid.T, ts uint32, typ gmrt.MRTType, sub gmrt.MRTSubTyper, body gmrt.Body) []byte {
	m, err := gmrt.NewMRTMessage(ts, typ, sub, body)
	if err != nil {
		rt.Fatal(err)
	}
	b, err := m.Serialize()
	if err != nil {
		rt.Fatal(err)
	}
	return b
}

// ribBytes encodes a table dump at ts: ann[peer][prefix] is the origin, 0 for
// none.
func ribBytes(rt *rapid.T, ts uint32, ann [][]uint32) []byte {
	peers := allPeers()
	var mp []*gmrt.Peer
	for _, p := range peers {
		mp = append(mp, gmrt.NewPeer(p.Addr.String(), p.Addr.String(), p.ASN, true))
	}
	out := record(rt, ts, gmrt.TABLE_DUMPv2, gmrt.PEER_INDEX_TABLE, gmrt.NewPeerIndexTable(collectorIP, "", mp))
	for pi, pfx := range synthPrefixes {
		var entries []*gmrt.RibEntry
		for slot, p := range peers {
			if o := ann[slot][pi]; o != 0 {
				entries = append(entries, gmrt.NewRibEntry(uint16(slot), ts-100, 0, pathAttrs(p.ASN, o), false)) //nolint:gosec // few peers
			}
		}
		if len(entries) == 0 {
			continue
		}
		out = append(out, record(rt, ts, gmrt.TABLE_DUMPv2, gmrt.RIB_IPV4_UNICAST, gmrt.NewRib(uint32(pi), addrPrefix(pfx), entries))...) //nolint:gosec // few prefixes
	}
	return out
}

func updateBytes(rt *rapid.T, ts uint32, p mrt.PeerKey, pfx netip.Prefix, origin uint32) []byte {
	var msg *bgp.BGPMessage
	if origin == 0 {
		msg = bgp.NewBGPUpdateMessage([]*bgp.IPAddrPrefix{addrPrefix(pfx)}, nil, nil)
	} else {
		msg = bgp.NewBGPUpdateMessage(nil, pathAttrs(p.ASN, origin), []*bgp.IPAddrPrefix{addrPrefix(pfx)})
	}
	body := gmrt.NewBGP4MPMessage(p.ASN, collectorAS, 0, p.Addr.String(), collectorIP, true, msg)
	return record(rt, ts, gmrt.BGP4MP, gmrt.MESSAGE_AS4, body)
}

func stateBytes(rt *rapid.T, ts uint32, p mrt.PeerKey, from, to gmrt.BGPState) []byte {
	body := gmrt.NewBGP4MPStateChange(p.ASN, collectorAS, 0, p.Addr.String(), collectorIP, true, from, to)
	return record(rt, ts, gmrt.BGP4MP, gmrt.STATE_CHANGE_AS4, body)
}

// synthSource generates days of input from synthDay0: a table dump every
// ribEvery and an update file every updEvery, as RouteViews names them. Update
// records are mostly in their file's span; some are late (stamped before the
// record preceding them) or spill a few seconds into the next file's span, as
// real files do. Some records are of the unlisted peer, and some are session
// resets.
func synthSource(rt *rapid.T, days int) *memSource {
	src := &memSource{}
	peers := allPeers()
	end := synthDay0.Add(time.Duration(days) * 24 * time.Hour)
	for t := synthDay0; t.Before(end); t = t.Add(ribEvery) {
		ann := make([][]uint32, len(peers))
		for slot := range ann {
			ann[slot] = make([]uint32, len(synthPrefixes))
			for pi := range ann[slot] {
				if rapid.IntRange(0, 2).Draw(rt, "rib-announced") > 0 {
					ann[slot][pi] = rapid.SampledFrom(synthOrigins).Draw(rt, "rib-origin")
				}
			}
		}
		ts := uint32(t.Unix()) //nolint:gosec // 2026
		src.add(FileRef{Name: t.Format("2006.01/RIBS/rib.20060102.1504.bz2"), Start: t, Kind: KindRIB}, ribBytes(rt, ts, ann))
	}
	for t := synthDay0; t.Before(end); t = t.Add(updEvery) {
		var b []byte
		start := uint32(t.Unix()) //nolint:gosec // 2026
		span := uint32(updEvery / time.Second)
		ts := start
		for range rapid.IntRange(0, 12).Draw(rt, "records") {
			switch rapid.IntRange(0, 9).Draw(rt, "when") {
			case 0: // late: up to 3 s before the previous record, maybe before the file
				ts -= min(ts-start+3, rapid.Uint32Range(0, 3).Draw(rt, "late"))
			case 1: // the last seconds of the span, or spilling past it
				ts = max(ts, start+span-2+rapid.Uint32Range(0, 4).Draw(rt, "spill"))
			case 2, 3: // the same second
			default:
				ts += rapid.Uint32Range(1, span/4).Draw(rt, "dt")
			}
			p := rapid.SampledFrom(peers).Draw(rt, "peer")
			switch rapid.IntRange(0, 9).Draw(rt, "kind") {
			case 0:
				b = append(b, stateBytes(rt, ts, p, gmrt.ESTABLISHED, gmrt.IDLE)...)
			case 1:
				b = append(b, stateBytes(rt, ts, p, gmrt.OPENCONFIRM, gmrt.ESTABLISHED)...)
			case 2, 3:
				b = append(b, updateBytes(rt, ts, p, rapid.SampledFrom(synthPrefixes).Draw(rt, "prefix"), 0)...)
			default:
				b = append(b, updateBytes(rt, ts, p, rapid.SampledFrom(synthPrefixes).Draw(rt, "prefix"),
					rapid.SampledFrom(synthOrigins).Draw(rt, "origin"))...)
			}
		}
		src.add(FileRef{Name: t.Format("2006.01/UPDATES/updates.20060102.1504.bz2"), Start: t, Kind: KindUpdates}, b)
	}
	return src
}
