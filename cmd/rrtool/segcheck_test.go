package main

import (
	"net/netip"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

func TestSegmentAgrees(t *testing.T) {
	p := netip.MustParsePrefix("10.0.0.0/8")
	const day0, day1 = 1000, 2000
	orig := []uint32{64496}
	seg := index.Result{Found: true, Prefix: p, Origins: orig, Since: 500, Until: 3000, PeersSeen: 4}
	tests := []struct {
		name string
		r    index.Result
		a    oracle.Answer
		want bool
	}{
		{"both not found", index.Result{}, oracle.Answer{}, true},
		{"found differs", seg, oracle.Answer{}, false},
		{"carried over the whole day", seg, oracle.Answer{Found: true, Prefix: p, Since: day0, End: day1, PeersSeen: 9}, true},
		{"other prefix", seg, oracle.Answer{Found: true, Prefix: netip.MustParsePrefix("10.0.0.0/9"), Since: day0, End: day1}, false},
		{"began inside the day: since must match", seg, oracle.Answer{Found: true, Prefix: p, Since: 1500, End: day1, PeersSeen: 4}, false},
		{"began inside the day, same", index.Result{Found: true, Prefix: p, Origins: orig, Since: 1500, Until: 2500, PeersSeen: 4},
			oracle.Answer{Found: true, Prefix: p, Since: 1500, End: day1, PeersSeen: 4}, true},
		{"peers differ inside the day", index.Result{Found: true, Prefix: p, Origins: orig, Since: 1500, Until: 2500, PeersSeen: 3},
			oracle.Answer{Found: true, Prefix: p, Since: 1500, End: day1, PeersSeen: 4}, false},
		{"ended inside the day: until must match", seg, oracle.Answer{Found: true, Prefix: p, Since: day0, End: 1800}, false},
		{"segment starts later than the day's dump", index.Result{Found: true, Prefix: p, Origins: orig, Since: 1200, Until: 3000},
			oracle.Answer{Found: true, Prefix: p, Since: day0, End: day1}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := segmentAgrees(tt.r, tt.a, orig, day0, day1); got != tt.want {
				t.Fatalf("segmentAgrees = %v, want %v", got, tt.want)
			}
		})
	}
	if segmentAgrees(seg, oracle.Answer{Found: true, Prefix: p, Since: day0, End: day1}, []uint32{64497}, day0, day1) {
		t.Fatal("other origins agree")
	}
}

func TestCompareRIB(t *testing.T) {
	a, b, c := netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("10.1.0.0/16"), netip.MustParsePrefix("192.0.2.0/24")
	sets := [][]uint32{nil, {64496}, {64497}, {64496, 64497}}
	ix, err := index.Build(1000, 5000, []reduce.Change{
		{T: 1000, Prefix: a, Set: 3, PeersSeen: 2},
		{T: 1000, Prefix: b, Set: 1, PeersSeen: 1},
		{T: 1000, Prefix: c, Set: 2, PeersSeen: 1},
		{T: 2000, Prefix: c, Set: 0},
	}, sets, nil)
	if err != nil {
		t.Fatal(err)
	}
	dump := map[netip.Prefix][]uint32{
		a:                                    {64496, 64497}, // agrees
		b:                                    {64497},        // origins differ
		netip.MustParsePrefix("10.2.0.0/16"): {1},            // missing
	}
	tl := compareRIB(ix, dump, 1500) // c announced in the segment, not in the dump: extra
	if tl.agree != 1 || tl.originsDiffer != 1 || tl.missing != 1 || tl.extra != 1 || tl.indexAnnounced != 3 {
		t.Fatalf("at 1500: %+v", tl)
	}
	if tl := compareRIB(ix, dump, 2500); tl.extra != 0 || tl.indexAnnounced != 2 {
		t.Fatalf("at 2500 (c withdrawn): %+v", tl)
	}
}

func TestOracleAlignFlag(t *testing.T) {
	tests := []struct {
		args         []string
		align        string
		betweenFiles bool
		wantErr      bool
	}{
		{[]string{"-day", "2026-11-07"}, "stream", false, false},
		{[]string{"-day", "2026-11-07", "-segment-dir", "data/store"}, "ingest", true, false},
		{[]string{"-day", "2026-11-07", "-segment-dir", "data/store", "-align", "stream"}, "stream", false, false},
		{[]string{"-day", "2026-11-07", "-align", "ingest"}, "ingest", true, false},
		{[]string{"-day", "2026-11-07", "-align", "sideways"}, "", false, true},
	}
	for _, tt := range tests {
		o, err := parseOracleFlags(tt.args)
		if tt.wantErr {
			if err == nil {
				t.Errorf("%v: want error", tt.args)
			}
			continue
		}
		if err != nil || o.align != tt.align || o.reduce.betweenFiles != tt.betweenFiles {
			t.Errorf("%v: align %q betweenFiles %v err %v, want %q %v", tt.args, o.align, o.reduce.betweenFiles, err, tt.align, tt.betweenFiles)
		}
	}
}

func TestDiffCause(t *testing.T) {
	const day = 1_800_000_000 - 1_800_000_000%86400 // a midnight UTC
	q := int64(day + 5*3600 + 1234)                 // a query time far from any boundary
	at := func(since, until int64) index.Result { return index.Result{Found: true, Since: since, Until: until} }
	tests := []struct {
		name string
		q    int64
		r    index.Result
		a    oracle.Answer
		want string
	}{
		{"after the init dump", q, at(day+17, day+9000), oracle.Answer{Since: day, End: day + 9000}, causeInitDump},
		{"query in the first seconds", day + 3, at(day, day+9000), oracle.Answer{Since: day, End: day + 9000}, causeInitDump},
		{"after a later dump", q, at(day+3600, day+7200+12), oracle.Answer{Since: day + 3600, End: day + 7200}, causeDump},
		{"after a file boundary", q, at(day+3600, day+4500+1), oracle.Answer{Since: day + 3600, End: day + 4500}, causeFileSeal},
		{"elsewhere", q, at(day+3700, day+4000), oracle.Answer{Since: day + 3700, End: day + 4100}, causeOther},
	}
	for _, tt := range tests {
		if got := diffCause(tt.q, tt.r, tt.a, day); got != tt.want {
			t.Errorf("%s: %s, want %s", tt.name, got, tt.want)
		}
	}
}
