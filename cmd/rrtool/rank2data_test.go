package main

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/fetch"
)

func TestScoreRanks(t *testing.T) {
	sc := scoreRanks([][3]int{{9, 3, 3}, {60, 51, 2}, {4, 50, 1}, {100, 7, 70}})
	if sc.N != 4 || sc.Best != [3]int{4, 3, 1} || sc.Median != [3]float64{34.5, 28.5, 2.5} || sc.Top50 != [3]int{2, 3, 3} {
		t.Fatalf("scoreRanks = %+v", sc)
	}
	if sc := scoreRanks([][3]int{{5, 5, 5}, {1, 9, 2}, {3, 3, 3}}); sc.Median != [3]float64{3, 5, 3} {
		t.Fatalf("odd median = %v", sc.Median)
	}
	if sc := scoreRanks(nil); sc.N != 0 || sc.Best != [3]int{} {
		t.Fatalf("empty = %+v", sc)
	}
}

func TestVictimContains(t *testing.T) {
	v := &victimSpace{pfx: map[netip.Prefix]bool{netip.MustParsePrefix("208.65.152.0/22"): true}}
	for p, want := range map[string]bool{
		"208.65.152.0/22": true, "208.65.153.0/24": true, "208.65.152.0/21": false, "208.65.156.0/24": false, "0.0.0.0/0": false,
	} {
		if got := v.contains(netip.MustParsePrefix(p)); got != want {
			t.Errorf("contains(%s) = %v, want %v", p, got, want)
		}
	}
}

func TestLoadRelations(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "caida"), 0o750); err != nil {
		t.Fatal(err)
	}
	// as-rel is bz2; the standard library cannot write bz2, so this test
	// covers as2org and the lock check; the as-rel parse runs on real files
	// in the rank2 runs (p2c_links in each report).
	org := "# format:aut|changed|aut_name|org_id|opaque_id|source\n16509|20180101|AMAZON-02|AMAZON-4-ARIN||ARIN\n7224|20180101|AMAZON-AES|AMAZON-4-ARIN||ARIN\n" +
		"# format:org_id|changed|org_name|country|source\nAMAZON-4-ARIN|20180101|Amazon.com, Inc.|US|ARIN\n"
	name := filepath.Join(root, "caida", "x.as-org2info.txt.gz")
	f, err := os.Create(name) //nolint:gosec // test temp dir
	if err != nil {
		t.Fatal(err)
	}
	zw := gzip.NewWriter(f)
	if _, err := zw.Write([]byte(org)); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(zw.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(name) //nolint:gosec // test temp dir
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	sums := map[string]fetch.Entry{"caida/x.as-org2info.txt.gz": {Path: "caida/x.as-org2info.txt.gz", SHA256: hex.EncodeToString(sum[:])}}
	r, info, err := loadRelations(context.Background(), sums, root, "", "x.as-org2info.txt.gz")
	if err != nil {
		t.Fatal(err)
	}
	if !r.Related(16509, 7224) || r.Related(16509, 3356) || info.OrgASes != 2 || info.ASRel != "" || info.P2CLinks != 0 {
		t.Fatalf("relations wrong: %+v", info)
	}
	// Not in the lock, or a changed file: refused.
	if _, _, err := loadRelations(context.Background(), map[string]fetch.Entry{}, root, "", "x.as-org2info.txt.gz"); err == nil {
		t.Fatal("unlocked file accepted")
	}
	sums["caida/x.as-org2info.txt.gz"] = fetch.Entry{SHA256: "00"}
	if _, _, err := loadRelations(context.Background(), sums, root, "", "x.as-org2info.txt.gz"); err == nil {
		t.Fatal("hash mismatch accepted")
	}
	// Both absent: relates nothing.
	if r, _, err := loadRelations(context.Background(), nil, root, "", ""); err != nil || r.Related(16509, 7224) {
		t.Fatal("absent sources relate")
	}
}
