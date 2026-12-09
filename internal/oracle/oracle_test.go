package oracle

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

func change(t uint32, p string, set uint32) reduce.Change {
	return reduce.Change{T: t, Prefix: netip.MustParsePrefix(p), Set: set}
}

func testChanges() []reduce.Change {
	return []reduce.Change{
		change(20, "10.1.0.0/16", 2),
		change(10, "10.0.0.0/8", 1),
		change(40, "10.1.0.0/16", 0), // out of order within the prefix: sorted
		change(30, "10.1.0.0/16", 2), // a repeat: same interval
		change(5, "2001:db8::/96", 3),
		change(50, "2001:db8::/96", 0),
		change(100, "10.0.0.0/8", 4), // at the end: nothing is left of it
	}
}

func TestFromChanges(t *testing.T) {
	want := []Interval{
		{Addr: [16]byte{10, 1}, Bits: 16, Start: 20, End: 40, Set: 2},
		{Addr: [16]byte{10}, Bits: 8, Start: 10, End: 100, Set: 1},
		{Addr: [16]byte{0x20, 0x01, 0x0d, 0xb8}, Bits: 96, V6: true, Start: 5, End: 50, Set: 3},
	}
	if got := FromChanges(100, testChanges()); !slices.Equal(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestLookup(t *testing.T) {
	iv := FromChanges(100, testChanges())
	var qs []Query
	for _, tc := range []struct {
		ip         string
		t          int64
		prefix     string // "" when not found
		set        uint32
		since, end int64
	}{
		{"10.1.2.3", 9, "", 0, 0, 0},
		{"10.1.2.3", 10, "10.0.0.0/8", 1, 10, 100},
		{"10.1.2.3", 20, "10.1.0.0/16", 2, 20, 40},
		{"10.1.2.3", 39, "10.1.0.0/16", 2, 20, 40},
		{"10.1.2.3", 40, "10.0.0.0/8", 1, 10, 100},
		{"::ffff:10.1.2.3", 39, "10.1.0.0/16", 2, 20, 40},
		{"10.2.0.0", 39, "10.0.0.0/8", 1, 10, 100},
		{"10.2.0.0", 100, "", 0, 0, 0},
		{"2001:db8::ffff:ffff%eth0", 49, "2001:db8::/96", 3, 5, 50},
		{"2001:db8::1:0:0", 49, "", 0, 0, 0},
		{"a01::", 39, "", 0, 0, 0},
	} {
		want := Answer{}
		if tc.prefix != "" {
			want = Answer{Found: true, Prefix: netip.MustParsePrefix(tc.prefix), Set: tc.set, Since: tc.since, End: tc.end}
		}
		q := Query{netip.MustParseAddr(tc.ip), tc.t}
		if got := Lookup(iv, q); got != want {
			t.Errorf("%v: got %+v, want %+v", q, got, want)
		}
		qs = append(qs, q)
	}
	qs = append(qs, Query{T: 39}) // no address
	checkBatch(t, iv, qs, 3)
}

// checkBatch compares LookupBatch with Lookup.
func checkBatch(t *testing.T, iv []Interval, qs []Query, workers int) {
	t.Helper()
	got, err := LookupBatch(context.Background(), iv, qs, workers)
	if err != nil {
		t.Fatal(err)
	}
	for i, q := range qs {
		if want := Lookup(iv, q); got[i] != want {
			t.Errorf("%v: batch %+v, want %+v", q, got[i], want)
		}
	}
}

// More than one block of intervals and of queries, neither a whole number, and
// covering prefixes on both sides of an interval block boundary.
func TestLookupBatchBlocks(t *testing.T) {
	var changes []reduce.Change
	ip := func(i int) netip.Addr { return netip.AddrFrom4([4]byte{10, byte(i >> 8), byte(i), 1}) } //nolint:gosec // low bytes wanted
	add := func(p netip.Prefix, set uint32) {
		changes = append(changes, reduce.Change{T: 10, Prefix: p.Masked(), Set: set})
	}
	add(netip.MustParsePrefix("10.0.0.0/8"), 1)
	for i := range intervalBlock + 10 {
		add(netip.PrefixFrom(ip(i), 24), 2)
	}
	add(netip.MustParsePrefix("10.0.0.0/9"), 3)
	add(netip.PrefixFrom(ip(intervalBlock-2), 32), 4)
	iv := FromChanges(100, changes)

	var qs []Query
	for i := range queryBlock + 7 {
		qs = append(qs, Query{ip(intervalBlock - 500 + i), 10})
	}
	for _, workers := range []int{1, 2, 16} {
		checkBatch(t, iv, qs, workers)
	}
	checkBatch(t, nil, qs[:5], 2)
	checkBatch(t, iv, nil, 2)
}

func TestLookupBatchErrors(t *testing.T) {
	qs := []Query{{netip.MustParseAddr("10.0.0.1"), 10}}
	if _, err := LookupBatch(context.Background(), nil, qs, 0); err == nil {
		t.Error("0 workers: want error")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := LookupBatch(ctx, nil, qs, 1); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

// The oracle is worth something only while it shares no code with the index.
func TestOracleDoesNotImportIndex(t *testing.T) {
	src, err := os.ReadFile("oracle.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), `routerewind/internal/index"`) || strings.Contains(string(src), "gaissmai/bart") {
		t.Error("oracle.go imports the index or its trie")
	}
}
