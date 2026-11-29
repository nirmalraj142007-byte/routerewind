package mrt

import "encoding/binary"

// Structural pre-checks, run before GoBGP decodes a record.
//
// GoBGP v3.37.0 walks length-delimited sections with unchecked uint16
// subtraction (BGPUpdate.DecodeFromBytes: withdrawn routes and path
// attributes; RibEntry.DecodeFromBytes: path attributes). A section length
// shorter than the element inside it wraps to ~65535 and the loop goes on
// reading the next section as more elements: a silent misparse, e.g. path
// attribute bytes read as withdrawn prefixes. These are the bugs fixed
// upstream for v4 only (CVE-2026-7736 / GO-2026-5427, and commit 9ce8936 for
// BGPUpdate); see docs/VERSIONS.md. A panic is recovered by the reader, but
// a misparse is not an error, so the bounds are checked here: every
// prefix and every path attribute must fit its declared section exactly.

// validAttrs reports whether b is exactly a sequence of path attribute TLVs
// (flags, type, 1- or 2-byte length, value).
func validAttrs(b []byte) bool {
	for len(b) > 0 {
		if len(b) < 3 {
			return false
		}
		hdr, n := 3, int(b[2])
		if b[0]&0x10 != 0 { // extended length
			if len(b) < 4 {
				return false
			}
			hdr, n = 4, int(binary.BigEndian.Uint16(b[2:4]))
		}
		if len(b) < hdr+n {
			return false
		}
		b = b[hdr+n:]
	}
	return true
}

// validPrefixes reports whether b is exactly a sequence of encoded prefixes
// (optional 4-byte path identifier, length byte, ceil(len/8) bytes) of at
// most maxBits each.
func validPrefixes(b []byte, addPath bool, maxBits int) bool {
	for len(b) > 0 {
		if addPath {
			if len(b) < 4 {
				return false
			}
			b = b[4:]
		}
		if len(b) < 1 || int(b[0]) > maxBits {
			return false
		}
		n := 1 + (int(b[0])+7)/8
		if len(b) < n {
			return false
		}
		b = b[n:]
	}
	return true
}

// validBGPUpdate checks the section structure of a BGP message whose bytes
// start at the marker. Messages other than UPDATE pass unchecked.
func validBGPUpdate(m []byte, addPath bool) bool {
	const hdrLen = 19
	if len(m) < hdrLen {
		return false
	}
	l := int(binary.BigEndian.Uint16(m[16:18]))
	if l < hdrLen || l > len(m) {
		return false
	}
	if m[18] != 2 { // not UPDATE
		return true
	}
	b := m[hdrLen:l]
	if len(b) < 2 {
		return false
	}
	wl := int(binary.BigEndian.Uint16(b[:2]))
	b = b[2:]
	if len(b) < wl || !validPrefixes(b[:wl], addPath, 32) {
		return false
	}
	b = b[wl:]
	if len(b) < 2 {
		return false
	}
	al := int(binary.BigEndian.Uint16(b[:2]))
	b = b[2:]
	if len(b) < al || !validAttrs(b[:al]) {
		return false
	}
	return validPrefixes(b[al:], addPath, 32)
}

// validRIBBody checks a RIB_IPV4/IPV6_UNICAST[_ADDPATH] body (RFC 6396
// §4.3.2, RFC 8050): sequence number, prefix, entry count, then entries whose
// path attributes exactly fill their declared length.
func validRIBBody(b []byte, maxBits int, addPath bool) bool {
	if len(b) < 5 || int(b[4]) > maxBits {
		return false
	}
	n := 5 + (int(b[4])+7)/8
	if len(b) < n+2 {
		return false
	}
	count := int(binary.BigEndian.Uint16(b[n : n+2]))
	b = b[n+2:]
	fixed := 8 // peer index 2, originated time 4, attribute length 2
	if addPath {
		fixed += 4
	}
	for range count {
		if len(b) < fixed {
			return false
		}
		al := int(binary.BigEndian.Uint16(b[fixed-2 : fixed]))
		b = b[fixed:]
		if len(b) < al || !validAttrs(b[:al]) {
			return false
		}
		b = b[al:]
	}
	return true
}
