package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"io"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/manifest"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
	"github.com/nirmalraj142007-byte/routerewind/internal/segment"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

var testNow = func() time.Time { return time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC) }

// localGen writes generation gen of a tiny index into st with its manifest,
// as ingest full does.
func localGen(t *testing.T, st store.Store, prefix string, gen uint64, peers []string) *index.Index {
	t.Helper()
	ctx := context.Background()
	sets := [][]uint32{nil, {64496}, {64497}}
	ix, err := index.Build(1000, 5000, []reduce.Change{
		{T: 1000, Prefix: netip.MustParsePrefix("10.0.0.0/8"), Set: 1, PeersSeen: 3},
		{T: 2000, Prefix: netip.MustParsePrefix("10.1.0.0/16"), Set: 2, PeersSeen: 2},
	}, sets, nil)
	if err != nil {
		t.Fatal(err)
	}
	ix.Gen = gen
	var seg, stb bytes.Buffer
	segSum, _, err := segment.Write(&seg, ix, segment.Meta{Gen: gen})
	if err != nil {
		t.Fatal(err)
	}
	stSum, _, err := segment.WriteState(&stb, &reduce.State{Sets: sets, CursorTime: 5000}, gen)
	if err != nil {
		t.Fatal(err)
	}
	ref := manifest.GenRef{
		Gen: gen, Segment: manifest.SegmentName(prefix, gen, segSum), State: manifest.StateName(prefix, gen, stSum),
		SegmentCRC: crc32.Checksum(seg.Bytes(), castagnoli), StateCRC: crc32.Checksum(stb.Bytes(), castagnoli),
		SHA256: hex.EncodeToString(segSum[:]), ChangesIndexed: int64(len(ix.Ev)), CreatedAt: testNow(),
	}
	for name, b := range map[string][]byte{ref.Segment: seg.Bytes(), ref.State: stb.Bytes()} {
		if _, err := st.Create(ctx, name, bytes.NewReader(b)); err != nil {
			t.Fatal(err)
		}
	}
	m := manifest.Manifest{Schema: manifest.Schema, Collector: "route-views2", Peers: peers, WindowDays: 28, Current: ref,
		InputCursor: manifest.Cursor{File: "2026.12/UPDATES/updates.20261204.2345.bz2", Time: time.Unix(5000, 0).UTC()}}
	old, objGen, err := manifest.Read(ctx, st, manifest.Name(prefix))
	if err != nil {
		t.Fatal(err)
	}
	if old.Current.Gen != 0 {
		m.Previous = []manifest.GenRef{old.Current}
	}
	if err := manifest.Commit(ctx, st, manifest.Name(prefix), m, objGen); err != nil {
		t.Fatal(err)
	}
	return ix
}

func TestPublish(t *testing.T) {
	ctx := context.Background()
	src, err := store.NewDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dst, err := store.NewDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	peers := []string{"192.0.2.1 AS64501"}
	want := localGen(t, src, "prod", 1, peers)
	// The destination already has generations 1 and 2 of the same lineage.
	localGen(t, dst, "prod", 1, peers)
	localGen(t, dst, "prod", 2, peers)
	before, objGen, _ := manifest.Read(ctx, dst, manifest.Name("prod"))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	// A dry run writes nothing.
	if _, err := publish(ctx, src, dst, "prod", true, testNow, log); err != nil {
		t.Fatal(err)
	}
	if _, g, _ := manifest.Read(ctx, dst, manifest.Name("prod")); g != objGen {
		t.Fatal("dry run committed")
	}

	res, err := publish(ctx, src, dst, "prod", false, testNow, log)
	if err != nil {
		t.Fatal(err)
	}
	if res.gen != 3 || res.localGen != 1 || res.expectGen != objGen {
		t.Fatalf("result %+v", res)
	}
	m, _, err := manifest.Read(ctx, dst, manifest.Name("prod"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Current.Gen != 3 || len(m.Previous) != 2 || m.Previous[0] != before.Current || m.InputCursor.Time.Unix() != 5000 {
		t.Fatalf("manifest %+v", m)
	}
	seg, _, err := dst.Read(ctx, m.Current.Segment)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(seg); hex.EncodeToString(sum[:]) != m.Current.SHA256 || crc32.Checksum(seg, castagnoli) != m.Current.SegmentCRC {
		t.Fatal("segment checksums do not match the manifest")
	}
	ix, _, err := segment.Load(ctx, bytes.NewReader(seg), int64(len(seg)))
	if err != nil {
		t.Fatal(err)
	}
	if ix.Gen != 3 || ix.SHA256() != want.SHA256() {
		t.Fatalf("published index gen %d, same content %v", ix.Gen, ix.SHA256() == want.SHA256())
	}
	stb, _, err := dst.Read(ctx, m.Current.State)
	if err != nil {
		t.Fatal(err)
	}
	if crc32.Checksum(stb, castagnoli) != m.Current.StateCRC {
		t.Fatal("state CRC")
	}

	// Publishing again reads the manifest afresh: the next generation.
	if res, err := publish(ctx, src, dst, "prod", false, testNow, log); err != nil || res.gen != 4 {
		t.Fatalf("second publish: %+v, %v", res, err)
	}
}

func TestPublishRefusesOtherLineage(t *testing.T) {
	ctx := context.Background()
	src, _ := store.NewDir(t.TempDir())
	dst, _ := store.NewDir(t.TempDir())
	localGen(t, src, "prod", 1, []string{"192.0.2.1 AS64501"})
	localGen(t, dst, "prod", 1, []string{"192.0.2.9 AS64509"})
	_, err := publish(ctx, src, dst, "prod", false, testNow, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "refusing to mix") {
		t.Fatalf("err %v", err)
	}
}

func TestPublishCorruptLocal(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	src, _ := store.NewDir(root)
	dst, _ := store.NewDir(t.TempDir())
	localGen(t, src, "prod", 1, nil)
	m, g, _ := manifest.Read(ctx, src, manifest.Name("prod"))
	m.Current.SegmentCRC++
	if err := manifest.Commit(ctx, src, manifest.Name("prod"), m, g); err != nil {
		t.Fatal(err)
	}
	_, err := publish(ctx, src, dst, "prod", false, testNow, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "CRC-32C") {
		t.Fatalf("err %v", err)
	}
	if _, g, _ := manifest.Read(ctx, dst, manifest.Name("prod")); g != 0 {
		t.Fatal("destination written")
	}
}

func TestCreateOnce(t *testing.T) {
	ctx := context.Background()
	st, _ := store.NewDir(t.TempDir())
	if err := createOnce(ctx, st, "a/b", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := createOnce(ctx, st, "a/b", []byte("x")); err != nil {
		t.Fatalf("retry with the same bytes: %v", err)
	}
	if err := createOnce(ctx, st, "a/b", []byte("y")); !errors.Is(err, store.ErrExists) {
		t.Fatalf("other bytes: %v", err)
	}
}

func TestVerifyIndex(t *testing.T) {
	sets := [][]uint32{nil, {64496}, {64497}, {64496, 64497}}
	var cs []reduce.Change
	for i := range uint32(200) {
		p := netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(i % 7), byte(i % 3), 0}), 16+int(i%3)*4).Masked()
		cs = append(cs, reduce.Change{T: 1000 + i*10, Prefix: p, Set: i % 4, PeersSeen: uint8(i%4) * 2}) //nolint:gosec // small
	}
	ix, err := index.Build(1000, 5000, cs, sets, []index.Interval{{Start: 1500, End: 1600}})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	res, err := verifyIndex(context.Background(), ix, 5000, 1, 2, &out)
	if err != nil {
		t.Fatal(err)
	}
	if !res.rebuildEqual || res.mismatches != 0 {
		t.Fatalf("%+v\n%s", res, out.String())
	}
	// A damaged event is caught by the rebuild or the oracle comparison.
	ix.Ev[len(ix.Ev)/2].Set ^= 1
	if res, _ := verifyIndex(context.Background(), ix, 5000, 1, 2, io.Discard); res.mismatches == 0 && res.rebuildEqual {
		t.Fatal("damage not detected")
	}
}
