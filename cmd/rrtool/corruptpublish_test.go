package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/manifest"
	"github.com/nirmalraj142007-byte/routerewind/internal/segment"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

func TestCorruptPublishThenRestore(t *testing.T) {
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	good, err := store.NewDir(t.TempDir()) // the local copy kept for the restore
	if err != nil {
		t.Fatal(err)
	}
	dst, err := store.NewDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	peers := []string{"192.0.2.1 AS64501"}
	want := localGen(t, good, "prod", 1, peers)
	localGen(t, dst, "prod", 1, peers)
	before, objGen, err := manifest.Read(ctx, dst, manifest.Name("prod"))
	if err != nil {
		t.Fatal(err)
	}
	goodSeg, _, err := dst.Read(ctx, before.Current.Segment)
	if err != nil {
		t.Fatal(err)
	}

	planned, err := corruptPublish(ctx, good, dst, "prod", true, testNow, log)
	if err != nil {
		t.Fatal(err)
	}
	if _, g, _ := manifest.Read(ctx, dst, manifest.Name("prod")); g != objGen || planned.Committed {
		t.Fatal("dry run committed")
	}
	res, err := corruptPublish(ctx, good, dst, "prod", false, testNow, log)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Committed || res.Segment != planned.Segment || res.State != planned.State || res.Gen != 2 || res.Section != "ev" {
		t.Fatalf("result %+v, planned %+v", res, planned)
	}
	m, _, err := manifest.Read(ctx, dst, manifest.Name("prod"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Current.Gen != 2 || m.Current.Segment != res.Segment || len(m.Previous) != 1 || m.Previous[0] != before.Current {
		t.Fatalf("manifest %+v", m)
	}
	bad, _, err := dst.Read(ctx, res.Segment)
	if err != nil {
		t.Fatal(err)
	}
	diff := 0
	for i := range bad {
		if bad[i] != goodSeg[i] {
			diff++
		}
	}
	if len(bad) != len(goodSeg) || diff != 1 {
		t.Fatalf("%d bytes differ", diff)
	}
	if _, _, err := segment.Load(ctx, bytes.NewReader(bad), int64(len(bad))); !errors.Is(err, segment.ErrChecksum) {
		t.Fatalf("load of the flipped segment: %v", err)
	}
	// The good objects are untouched.
	if again, _, err := dst.Read(ctx, before.Current.Segment); err != nil || !bytes.Equal(again, goodSeg) {
		t.Fatalf("good segment changed: %v", err)
	}

	// The restore: publish the local copy over the corrupt generation.
	restored, err := publish(ctx, good, dst, "prod", false, testNow, log)
	if err != nil {
		t.Fatal(err)
	}
	seg, _, err := dst.Read(ctx, restored.segment)
	if err != nil {
		t.Fatal(err)
	}
	ix, _, err := segment.Load(ctx, bytes.NewReader(seg), int64(len(seg)))
	if err != nil {
		t.Fatal(err)
	}
	if ix.Gen != 3 || ix.SHA256() != want.SHA256() {
		t.Fatalf("restored generation %d, same content %v", ix.Gen, ix.SHA256() == want.SHA256())
	}
}

func TestCorruptPublishNeedsDestination(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, args := range [][]string{nil, {"-bucket", "b", "-to-dir", "d"}} {
		if err := runCorruptPublish(context.Background(), args, io.Discard, log); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
}
