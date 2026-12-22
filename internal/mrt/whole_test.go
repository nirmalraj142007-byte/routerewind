package mrt

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/osrg/gobgp/v3/pkg/packet/bgp"
	gmrt "github.com/osrg/gobgp/v3/pkg/packet/mrt"
)

// decodeWhole is the decoder as it was before splitPrefixes: GoBGP decodes
// every message whole, prefixes included. It is the reference for
// updateDecoder.decode, which must emit the same updates and count the same
// errors on any input.
func (d *updateDecoder) decodeWhole(h *gmrt.MRTHeader, body []byte) outcome {
	hh := *h
	if h.Type == gmrt.BGP4MP_ET {
		if len(body) < 4 {
			return d.decode(h, body)
		}
		body = body[4:]
		hh.Type, hh.Len = gmrt.BGP4MP, hh.Len-4
	}
	if hh.Type != gmrt.BGP4MP {
		return d.decode(h, body)
	}
	d.ups, d.state = d.ups[:0], nil
	switch gmrt.MRTSubTypeBGP4MP(hh.SubType) {
	case gmrt.MESSAGE, gmrt.MESSAGE_AS4:
		_, raw, ok := splitBGP4MP(body, hh.SubType == uint16(gmrt.MESSAGE_AS4))
		if !ok || !validBGPUpdate(raw, false) {
			return bad
		}
		msg, err := gmrt.ParseMRTBody(&hh, body)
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
		return d.fromBGP(hh.Timestamp, peer, m.BGPMessage, hh.SubType == uint16(gmrt.MESSAGE), false, nil, nil)
	case gmrt.MESSAGE_ADDPATH, gmrt.MESSAGE_AS4_ADDPATH:
		peer, raw, ok := splitBGP4MP(body, hh.SubType == uint16(gmrt.MESSAGE_AS4_ADDPATH))
		if !ok || !validBGPUpdate(raw, true) {
			return bad
		}
		bm, err := bgp.ParseBGPMessage(raw, addPathOpt)
		if err != nil {
			return bad
		}
		return d.fromBGP(hh.Timestamp, peer, bm, hh.SubType == uint16(gmrt.MESSAGE_ADDPATH), true, nil, nil)
	default:
		return d.decode(&hh, body) // the timestamp is already stripped
	}
}

// sameAsWhole decodes data both ways and fails on the first record that
// differs: its outcome, or an update or AS path it gives.
func sameAsWhole(t *testing.T, data []byte) (records, updates int) {
	t.Helper()
	got, want := &updateDecoder{withPath: true}, &updateDecoder{withPath: true}
	_, _ = loop(context.Background(), bytes.NewReader(data), func(h *gmrt.MRTHeader, body []byte) outcome {
		records++
		w := safeDecode(want.decodeWhole, h, body)
		g := safeDecode(got.decode, h, body)
		if g != w {
			t.Fatalf("record %d: outcome %d, whole %d; body %x", records, g, w, body)
		}
		if g != decoded {
			return g
		}
		if !slices.Equal(got.ups, want.ups) || (got.state == nil) != (want.state == nil) || (got.state != nil && *got.state != *want.state) {
			t.Fatalf("record %d: %+v %+v, whole %+v %+v; body %x", records, got.ups, got.state, want.ups, want.state, body)
		}
		if got.state == nil && !slices.Equal(got.path, want.path) {
			t.Fatalf("record %d: path %v, whole %v", records, got.path, want.path)
		}
		updates += len(got.ups)
		return g
	}, func(*Stats) error { return nil })
	return records, updates
}

func TestSplitPrefixesSameAsWhole(t *testing.T) {
	fix := readFixture(t, updatesFixture)
	if r, u := sameAsWhole(t, fix); r != 300 || u == 0 {
		t.Fatalf("fixture: %d records, %d updates", r, u)
	}
	for _, in := range malformedUpdates() {
		sameAsWhole(t, in.rec)
	}
	attrs := cat(attrOrigin, attrASPath, attrNextHop)
	withdrawn := []byte{0, 8, 10, 23, 198, 51, 101} // 0.0.0.0/0, 10.0.0.0/8, and /23 with a host bit set
	mpUnreach := []byte{0x80, 15, 7, 0, 2, 1, 24, 0x20, 0x01, 0x0d}
	for _, tc := range []struct {
		name    string
		body    []byte
		updates int
	}{
		{"both sections", cat(u16(len(withdrawn)), withdrawn, u16(len(attrs)), attrs, nlri24, []byte{32, 192, 0, 2, 1}), 5},
		{"withdrawn only", cat(u16(len(withdrawn)), withdrawn, u16(0)), 3},
		{"NLRI without attributes", cat(u16(0), u16(0), nlri24), 1},
		{"with an MP attribute", cat(u16(len(withdrawn)), withdrawn, u16(len(attrs)+len(mpUnreach)), attrs, mpUnreach, nlri24), 5},
		{"End-of-RIB", cat(u16(0), u16(0)), 0},
		{"ORIGIN of two bytes beside NLRI", cat(u16(0), u16(5), []byte{0x40, 1, 2, 0, 0}, nlri24), 0},
		// Two bytes of NLRI that read as a PREFIX_SID attribute's flags and type.
		{"NLRI that looks like an attribute", cat(u16(0), u16(len(attrs)), attrs, []byte{16, 40, 0}), 1},
	} {
		if r, u := sameAsWhole(t, updateMRT(bgpMessage(2, tc.body, 0))); r != 1 || u != tc.updates {
			t.Errorf("%s: %d records, %d updates, want 1 and %d", tc.name, r, u, tc.updates)
		}
	}
}

// Every record of real files, when data/raw is there: the first file of each
// month's update directory, eras from 2008 to 2026.
func TestSplitPrefixesSameAsWhole_Real(t *testing.T) {
	if os.Getenv("RR_REAL_DATA") != "1" {
		t.Skip("set RR_REAL_DATA=1 to run on data/raw")
	}
	files, err := filepath.Glob("../../data/raw/route-views2/*/UPDATES/updates.*.0000.bz2")
	if err != nil || len(files) == 0 {
		t.Skipf("no files: %v", err)
	}
	slices.Sort(files)
	seen := map[string]int{}
	for _, f := range files {
		if month := filepath.Dir(f); seen[month] >= 2 {
			continue
		} else {
			seen[month]++
		}
		rc, err := Open(f)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		r, u := sameAsWhole(t, data)
		t.Logf("%s: %d records, %d updates, all the same", filepath.Base(f), r, u)
	}
}
