package mrt

import (
	"encoding/binary"
	"net/netip"

	"github.com/osrg/gobgp/v3/pkg/packet/bgp"
)

// pathOrigin returns the origin AS of a path: the last ASN of the AS path,
// or ASSetOrigin (with asSet true) when the last segment is an AS_SET or
// AS_CONFED_SET. An empty or missing AS path (iBGP, locally originated)
// gives origin 0.
//
// AS4_PATH (RFC 6793 §4.2.3): GoBGP exposes AS_PATH and AS4_PATH as separate
// attributes and does not merge them. When AS_PATH was decoded with 2-byte
// ASNs and an AS4_PATH is present and not longer than AS_PATH, the AS4_PATH
// is the true tail of the path, so the origin is taken from it.
func pathOrigin(attrs []bgp.PathAttributeInterface) (origin uint32, asSet bool) {
	var asPath *bgp.PathAttributeAsPath
	var as4Path *bgp.PathAttributeAs4Path
	for _, a := range attrs {
		switch v := a.(type) {
		case *bgp.PathAttributeAsPath:
			asPath = v
		case *bgp.PathAttributeAs4Path:
			as4Path = v
		}
	}
	if asPath == nil {
		return 0, false
	}
	if as4Path != nil && len(as4Path.Value) > 0 && is2Byte(asPath) &&
		pathLen(asPath.Value) >= pathLen4(as4Path.Value) {
		for i := len(as4Path.Value) - 1; i >= 0; i-- {
			if o, s, ok := segOrigin(as4Path.Value[i].Type, as4Path.Value[i].AS); ok {
				return o, s
			}
		}
	}
	for i := len(asPath.Value) - 1; i >= 0; i-- {
		seg := asPath.Value[i]
		if o, s, ok := segOrigin(seg.GetType(), seg.GetAS()); ok {
			return o, s
		}
	}
	return 0, false
}

// segOrigin gives the origin contributed by a segment; ok is false for an
// empty segment (the caller then looks at the previous one).
func segOrigin(typ uint8, as []uint32) (origin uint32, asSet, ok bool) {
	if len(as) == 0 {
		return 0, false, false
	}
	switch typ {
	case bgp.BGP_ASPATH_ATTR_TYPE_SET, bgp.BGP_ASPATH_ATTR_TYPE_CONFED_SET:
		return ASSetOrigin, true, true
	default:
		return as[len(as)-1], false, true
	}
}

func is2Byte(p *bgp.PathAttributeAsPath) bool {
	for _, seg := range p.Value {
		if _, ok := seg.(*bgp.AsPathParam); ok {
			return true
		}
	}
	return false
}

// pathLen counts path length the RFC 6793 way: an AS_SET counts as 1,
// confederation segments count as 0.
func pathLen(segs []bgp.AsPathParamInterface) int {
	n := 0
	for _, s := range segs {
		n += segLen(s.GetType(), len(s.GetAS()))
	}
	return n
}

func pathLen4(segs []*bgp.As4PathParam) int {
	n := 0
	for _, s := range segs {
		n += segLen(s.Type, len(s.AS))
	}
	return n
}

func segLen(typ uint8, n int) int {
	switch typ {
	case bgp.BGP_ASPATH_ATTR_TYPE_SET:
		return 1
	case bgp.BGP_ASPATH_ATTR_TYPE_CONFED_SET, bgp.BGP_ASPATH_ATTR_TYPE_CONFED_SEQ:
		return 0
	default:
		return n
	}
}

// prefixFrom converts a GoBGP unicast prefix to a canonical netip.Prefix.
// ok is false for any other NLRI type or an out-of-range length.
func prefixFrom(p bgp.AddrPrefixInterface) (netip.Prefix, bool) {
	var d *bgp.IPAddrPrefixDefault
	switch v := p.(type) {
	case *bgp.IPAddrPrefix:
		d = &v.IPAddrPrefixDefault
	case *bgp.IPv6AddrPrefix:
		d = &v.IPAddrPrefixDefault
	default:
		return netip.Prefix{}, false
	}
	a, ok := netip.AddrFromSlice(d.Prefix)
	if !ok {
		return netip.Prefix{}, false
	}
	if p.AFI() == bgp.AFI_IP {
		a = a.Unmap()
		if !a.Is4() {
			return netip.Prefix{}, false
		}
	} else if a.Is4() {
		a = netip.AddrFrom16(a.As16())
	}
	pfx := netip.PrefixFrom(a, int(d.Length))
	if !pfx.IsValid() {
		return netip.Prefix{}, false
	}
	return pfx.Masked(), true
}

// appendPathASNs appends every ASN of the AS_PATH and AS4_PATH segments of
// attrs to dst.
func appendPathASNs(dst []uint32, attrs []bgp.PathAttributeInterface) []uint32 {
	for _, a := range attrs {
		switch v := a.(type) {
		case *bgp.PathAttributeAsPath:
			for _, seg := range v.Value {
				dst = append(dst, seg.GetAS()...)
			}
		case *bgp.PathAttributeAs4Path:
			for _, seg := range v.Value {
				dst = append(dst, seg.AS...)
			}
		}
	}
	return dst
}

// as2Path makes the AS_PATH of attrs 2-byte, for a record whose session
// carried 2-byte ASNs (BGP4MP MESSAGE and MESSAGE_ADDPATH, TABLE_DUMP).
// GoBGP picks the ASN size of an AS_PATH from its bytes, trying 4 bytes
// first, so a 2-byte path that also parses as 4-byte segments is misread:
// SEQ{7160 43894} SEQ{x} decodes as SEQ{469281654 (7160<<16|43894) ...}.
// A misread path's bytes are exactly its segments' 4-byte serialization,
// so they are rebuilt and decoded again as 2-byte segments. It reports
// false if they are not a valid 2-byte path (the record is then bad).
// AS4_PATH is always 4-byte and is left alone.
func as2Path(attrs []bgp.PathAttributeInterface) bool {
	for _, a := range attrs {
		p, ok := a.(*bgp.PathAttributeAsPath)
		if !ok || len(p.Value) == 0 || is2Byte(p) {
			continue
		}
		var raw []byte
		for _, seg := range p.Value {
			s, ok := seg.(*bgp.As4PathParam)
			if !ok {
				return false
			}
			b, err := s.Serialize()
			if err != nil {
				return false
			}
			raw = append(raw, b...)
		}
		segs, ok := decodePath2(raw)
		if !ok {
			return false
		}
		p.Value = segs
	}
	return true
}

// decodePath2 decodes raw as 2-byte AS_PATH segments, all of raw.
func decodePath2(raw []byte) ([]bgp.AsPathParamInterface, bool) {
	var segs []bgp.AsPathParamInterface
	for len(raw) > 0 {
		if len(raw) < 2 || raw[0] == 0 || raw[0] > bgp.BGP_ASPATH_ATTR_TYPE_CONFED_SET || raw[1] == 0 {
			return nil, false
		}
		typ, n := raw[0], int(raw[1])
		raw = raw[2:]
		if len(raw) < 2*n {
			return nil, false
		}
		as := make([]uint16, n)
		for i := range as {
			as[i] = binary.BigEndian.Uint16(raw[2*i:])
		}
		raw = raw[2*n:]
		segs = append(segs, bgp.NewAsPathParam(typ, as))
	}
	return segs, true
}
