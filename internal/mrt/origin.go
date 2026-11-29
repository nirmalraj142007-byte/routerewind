package mrt

import (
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
