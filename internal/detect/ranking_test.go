package detect

import (
	"slices"
	"testing"
)

// rankingInput is hand-made: each conflict differs from a neighbour in one
// key, so the expected orders below pin every comparison.
func rankingInput() []Conflict {
	return []Conflict{
		{Child: 1, Ancestor: 0, Start: 100, End: 200, PeersSeen: 5, Addresses: 256},  // a
		{Child: 2, Ancestor: 0, Start: 100, End: 900, PeersSeen: 9, Addresses: 256},  // b: most peers
		{Child: 3, Ancestor: 0, Start: 150, End: 160, PeersSeen: 5, Addresses: 1024}, // c: same peers as a, more addresses
		{Child: 4, Ancestor: 0, Start: 50, End: 60, PeersSeen: 5, Addresses: 256},    // d: same peers and addresses as a, earlier
		{Child: 5, Ancestor: 0, Start: 0, End: 9999, PeersSeen: 17, Addresses: 1 << 24},
		{Child: 6, Ancestor: 1, Start: 50, End: 60, PeersSeen: 5, Addresses: 256}, // f: ties d except Child
		{Child: 6, Ancestor: 0, Start: 50, End: 60, PeersSeen: 5, Addresses: 256}, // g: ties f except Ancestor
	}
}

func children(rs []Ranked) []int32 {
	var out []int32
	for i, r := range rs {
		if r.Rank != i+1 {
			panic("ranks not 1..n")
		}
		out = append(out, r.C.Child*10+r.C.Ancestor)
	}
	return out
}

func TestRankDDR13(t *testing.T) {
	in := rankingInput()
	orig := slices.Clone(in)
	got := children(RankDDR13(in, 0))
	// Child 5 began at the window start (Start == windowStart): dropped.
	// b (9 peers); then 5 peers: c (1024 addresses), then 256 addresses by
	// start: d, g, f (child 6, ancestor 0 before 1), a.
	want := []int32{20, 30, 40, 60, 61, 10}
	if !slices.Equal(got, want) {
		t.Fatalf("RankDDR13 = %v, want %v", got, want)
	}
	if !slices.Equal(in, orig) {
		t.Fatal("input modified")
	}
}

func TestRankByDuration(t *testing.T) {
	got := children(RankByDuration(rankingInput(), 0))
	// b 800, a 100, then 10 s each by start: d, g, f, c.
	want := []int32{20, 10, 40, 60, 61, 30}
	if !slices.Equal(got, want) {
		t.Fatalf("RankByDuration = %v, want %v", got, want)
	}
}

func TestRankByAddresses(t *testing.T) {
	got := children(RankByAddresses(rankingInput(), 0))
	// c 1024, then 256 by start: d, g, f, then a and b at 100 by child.
	want := []int32{30, 40, 60, 61, 10, 20}
	if !slices.Equal(got, want) {
		t.Fatalf("RankByAddresses = %v, want %v", got, want)
	}
}

func TestRankWindowStart(t *testing.T) {
	if got := RankDDR13(rankingInput(), 100); len(got) != 1 || got[0].C.Child != 3 {
		t.Fatalf("windowStart 100: %+v, want only child 3", got)
	}
	if got := RankDDR13(nil, 0); len(got) != 0 {
		t.Fatalf("nil input: %+v", got)
	}
}
