package mrt

import (
	"bytes"
	"context"
	"net/netip"
	"runtime"
	"testing"

	"github.com/osrg/gobgp/v3/pkg/packet/bgp"
)

// maxFuzzInput bounds fuzz inputs. With it, an input can make the reader
// allocate at most one MaxRecordBytes body buffer plus GoBGP's objects for a
// few kilobytes of attributes, well inside the 2 MiB budget checked below.
const (
	maxFuzzInput = 32 << 10
	maxFuzzAlloc = 2 << 20
)

// Seeds: testdata/fuzz/FuzzReadUpdates and testdata/fuzz/FuzzReadRIB hold
// the first 4 KB of each fixture; the malformed advisory inputs of
// malformed_test.go are added with f.Add.

func FuzzReadUpdates(f *testing.F) {
	for _, in := range malformedUpdates() {
		f.Add(in.rec)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxFuzzInput {
			t.Skip()
		}
		checkAlloc(t, func() {
			st, _ := ReadUpdates(context.Background(), bytes.NewReader(data),
				func(u Update) error {
					if !u.Prefix.IsValid() || u.Prefix != u.Prefix.Masked() {
						t.Fatalf("non-canonical prefix %v", u.Prefix)
					}
					return nil
				},
				func(StateChange) error { return nil })
			if st.DecodedBytes > int64(len(data)) {
				t.Fatalf("decoded %d bytes from %d", st.DecodedBytes, len(data))
			}
		})
		sameAsWhole(t, data)
	})
}

func FuzzReadRIB(f *testing.F) {
	// Small seeds (a one-peer index + the malformed record): Go's
	// minimizer is roughly quadratic in input size, and kilobyte seeds kept
	// every worker minimizing for a whole 30 s CI run.
	for _, in := range malformedRIBs() {
		f.Add(cat(tinyPeerIndex, in.rec))
	}
	// A TABLE_DUMP (v1) record: no peer index table.
	f.Add(tableDumpV1(f, 1, netip.MustParsePrefix("198.51.100.0/24"), netip.MustParseAddr("192.0.2.7"), 64500,
		bgp.NewPathAttributeAsPath([]bgp.AsPathParamInterface{bgp.NewAsPathParam(bgp.BGP_ASPATH_ATTR_TYPE_SEQ, []uint16{64500, 64501})})))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxFuzzInput {
			t.Skip()
		}
		checkAlloc(t, func() {
			st, _ := ReadRIB(context.Background(), bytes.NewReader(data), func(e RIBEntry) error {
				if !e.Prefix.IsValid() || e.Prefix != e.Prefix.Masked() {
					t.Fatalf("non-canonical prefix %v", e.Prefix)
				}
				return nil
			})
			if st.DecodedBytes > int64(len(data)) {
				t.Fatalf("decoded %d bytes from %d", st.DecodedBytes, len(data))
			}
		})
	})
}

func checkAlloc(t *testing.T, fn func()) {
	t.Helper()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > maxFuzzAlloc {
		t.Fatalf("allocated %d bytes for a %s input, budget %d", got, "fuzz", maxFuzzAlloc)
	}
}
