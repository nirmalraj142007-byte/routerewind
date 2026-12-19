package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/detect"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// A /24 announced by AS10297 twice (2 peers, then 1), with a gap between.
func TestHijackSpans(t *testing.T) {
	const base = int64(1_524_556_800)
	p := netip.MustParsePrefix("205.251.193.0/24")
	sets := [][]uint32{nil, {16509}, {10297}, {10297, 16509}}
	ix, err := index.Build(base, base+1000, []reduce.Change{
		{T: uint32(base), Prefix: p, Set: 1, PeersSeen: 5},
		{T: uint32(base + 100), Prefix: p, Set: 2, PeersSeen: 1},
		{T: uint32(base + 150), Prefix: p, Set: 3, PeersSeen: 2},
		{T: uint32(base + 300), Prefix: p, Set: 1, PeersSeen: 5},
		{T: uint32(base + 700), Prefix: p, Set: 2, PeersSeen: 3},
	}, sets, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := hijackSpans(ix, 0)
	want := []hijackSpan{
		{StartUnix: base + 100, EndUnix: base + 300, PeersAtStart: 1, PeersMax: 2},
		{StartUnix: base + 700, EndUnix: base + 1000, PeersAtStart: 3, PeersMax: 3, Open: true},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("spans = %+v, want %+v", got, want)
	}
}

func TestFirstReflect(t *testing.T) {
	cell := func(h bool) map[string]snapCell { return map[string]snapCell{"a": {Hijack: h}} }
	snaps := []snapRow{
		{Kind: "rib", AtUnix: 100, Cells: cell(false)},
		{Kind: "rib", AtUnix: 200, Cells: cell(true)},
		{Kind: "caida", AtUnix: 250, Cells: cell(true)},
		{Kind: "rib", AtUnix: 300, Cells: cell(false)},
	}
	if r := firstReflect(snaps, "a", 150, true); !r.Reflect || r.LagS != 50 {
		t.Errorf("start: %+v, want lag 50", r)
	}
	if r := firstReflect(snaps, "a", 210, false); !r.Reflect || r.LagS != 90 {
		t.Errorf("end: %+v, want lag 90 (the CAIDA row is not a 2-hourly dump)", r)
	}
	if r := firstReflect(snaps, "a", 301, false); r.Reflect {
		t.Errorf("no dump after 301: %+v", r)
	}
}

func TestCaidaSnapshot(t *testing.T) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write([]byte("205.251.192.0\t23\t16509\n205.251.198.0\t23\t16509_38895\n205.251.199.0\t24\t10297,16509\n"))
	_ = zw.Close()
	slashes := []netip.Prefix{netip.MustParsePrefix("205.251.193.0/24"), netip.MustParsePrefix("205.251.199.0/24"), netip.MustParsePrefix("205.251.198.0/24"), netip.MustParsePrefix("9.9.9.0/24")}
	row, err := caidaSnapshot(context.Background(), "routeviews-rv2-20180424-1400.pfx2as.gz", buf.Bytes(), slashes)
	if err != nil {
		t.Fatal(err)
	}
	if row.At != "2018-04-24T14:00:00Z" {
		t.Errorf("snapshot time = %s, want the file name's", row.At)
	}
	if c := row.Cells["205.251.193.0/24"]; c.Matched != "205.251.192.0/23" || !slices.Equal(c.Origins, []uint32{16509}) || row.Exact["205.251.193.0/24"] {
		t.Errorf("covered /24: %+v exact=%v", c, row.Exact["205.251.193.0/24"])
	}
	if c := row.Cells["205.251.199.0/24"]; !c.Hijack || !slices.Equal(c.Origins, []uint32{10297, 16509}) || !row.Exact["205.251.199.0/24"] {
		t.Errorf("MOAS /24: %+v", c)
	}
	if c := row.Cells["205.251.198.0/24"]; !slices.Equal(c.Origins, []uint32{16509, 38895}) {
		t.Errorf("AS set: %+v", c)
	}
	if c := row.Cells["9.9.9.0/24"]; c.Matched != "" {
		t.Errorf("absent: %+v", c)
	}
	if _, err := caidaSnapshot(context.Background(), "x.gz", buf.Bytes(), slashes); err == nil {
		t.Error("a file name without a time was accepted")
	}
}

func TestAncestorOtherSeconds(t *testing.T) {
	const base = int64(1_700_000_000)
	child := netip.MustParsePrefix("10.1.0.0/16")
	anc := netip.MustParsePrefix("10.0.0.0/8")
	sets := [][]uint32{nil, {64496}, {64497}}
	ix, err := index.Build(base, base+1000, []reduce.Change{
		{T: uint32(base), Prefix: anc, Set: 1, PeersSeen: 3},
		{T: uint32(base), Prefix: child, Set: 1, PeersSeen: 3},       // cover's origin announces the child ...
		{T: uint32(base + 100), Prefix: child, Set: 2, PeersSeen: 3}, // ... then another origin ...
		{T: uint32(base + 400), Prefix: child, Set: 1, PeersSeen: 3}, // ... and the cover's again
	}, sets, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, _, err := detect.Detect(context.Background(), ix, base, base+1000, detect.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var c detect.Conflict
	for _, x := range cs {
		if x.Start == base+100 {
			c = x
		}
	}
	if c.End != base+400 {
		t.Fatalf("conflict = %+v", c)
	}
	if got := ancestorOtherSeconds(ix, c, []uint32{64496}); got != 100+600 {
		t.Errorf("other seconds = %d, want 700 (100 before and 600 after)", got)
	}
}

func TestReplaceMDSection(t *testing.T) {
	f := filepath.Join(t.TempDir(), "d.md")
	if err := os.WriteFile(f, []byte("# T\n\n## A\n\nx\n\n## "+triageHeading+"\n\nold\n\n## B\n\ny\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := replaceMDSection(f, triageHeading, "## "+triageHeading+"\n\nnew\n"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(f) //nolint:gosec // test file in t.TempDir
	s := string(b)
	if strings.Contains(s, "old") || !strings.Contains(s, "new") || !strings.Contains(s, "## A") || !strings.Contains(s, "## B") || strings.Count(s, triageHeading) != 1 {
		t.Fatalf("after replace:\n%s", s)
	}
	if err := replaceMDSection(f, triageHeading, "## "+triageHeading+"\n\nnewer\n"); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(f) //nolint:gosec // test file in t.TempDir
	if strings.Count(string(b), triageHeading) != 1 || !strings.Contains(string(b), "newer") {
		t.Fatalf("second replace:\n%s", b)
	}
}
