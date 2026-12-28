package main

// rrtool corrupt-publish: the injection of failure test F4. It copies the
// current generation's segment and reducer state under new object names, flips
// one bit inside the segment's ev section, and commits a manifest naming the
// copies as the next generation.
//
//	rrtool corrupt-publish -prefix prod (-bucket NAME | -to-dir DIR) [-from-dir DIR] [-dry-run]
//
// The manifest keeps the CRC-32C and SHA-256 of the unflipped bytes, so the
// stored object differs from what its writer recorded, as after corruption in
// storage. Only new objects are created; nothing is overwritten or deleted.
// There is no default destination: a bucket must be named.
//
// -from-dir reads the two objects from a local copy instead of the destination
// (they must have the CRC-32C the destination's manifest records). -dry-run
// writes nothing and prints the names a real run would use, so that a script
// knows what to undo before it commits.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/manifest"
	"github.com/nirmalraj142007-byte/routerewind/internal/segment"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

type corruptResult struct {
	GoodGen     uint64 `json:"good_gen"`
	GoodSegment string `json:"good_segment"`
	Gen         uint64 `json:"gen"`
	Segment     string `json:"segment"`
	State       string `json:"state"`
	// The one flipped bit: byte offset in the object, and the bit's number.
	FlippedByte uint64 `json:"flipped_byte"`
	FlippedBit  int    `json:"flipped_bit"`
	Section     string `json:"section"`
	Committed   bool   `json:"committed"`
}

func runCorruptPublish(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	var prefix, bucket, toDir, fromDir string
	var dryRun bool
	fs := flag.NewFlagSet("corrupt-publish", flag.ContinueOnError)
	fs.StringVar(&prefix, "prefix", "prod", "environment prefix")
	fs.StringVar(&bucket, "bucket", "", "destination bucket (no default: it must be named)")
	fs.StringVar(&toDir, "to-dir", "", "destination directory store instead of a bucket")
	fs.StringVar(&fromDir, "from-dir", "", "read the current objects from this local copy instead of the destination")
	fs.BoolVar(&dryRun, "dry-run", false, "print what would be written, and write nothing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("corrupt-publish: unexpected arguments %v", fs.Args())
	}
	if (bucket == "") == (toDir == "") {
		return errors.New("corrupt-publish: give exactly one of -bucket and -to-dir")
	}
	var dst store.Store
	if toDir != "" {
		d, err := store.NewDir(toDir)
		if err != nil {
			return err
		}
		dst = d
	} else {
		g, err := store.NewGCS(ctx, bucket)
		if err != nil {
			return err
		}
		defer func() { _ = g.Close() }()
		dst = g
	}
	src := dst
	if fromDir != "" {
		d, err := store.NewDir(fromDir)
		if err != nil {
			return err
		}
		src = d
	}
	res, err := corruptPublish(ctx, src, dst, prefix, dryRun, time.Now, log)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(res)
}

func corruptPublish(ctx context.Context, src, dst store.Store, prefix string, dryRun bool, now func() time.Time, log *slog.Logger) (corruptResult, error) {
	var res corruptResult
	fail := func(err error) (corruptResult, error) { return res, fmt.Errorf("corrupt-publish: %w", err) }
	m, objGen, err := manifest.Read(ctx, dst, manifest.Name(prefix))
	if err != nil {
		return fail(err)
	}
	if m.Current.Gen == 0 {
		return fail(fmt.Errorf("no generation under %q", prefix))
	}
	cur := m.Current
	seg, err := readChecked(ctx, src, cur.Segment, cur.SegmentCRC)
	if err != nil {
		return fail(err)
	}
	state, err := readChecked(ctx, src, cur.State, cur.StateCRC)
	if err != nil {
		return fail(err)
	}
	sections, err := segment.Sections(bytes.NewReader(seg), int64(len(seg)))
	if err != nil {
		return fail(err)
	}
	res = corruptResult{GoodGen: cur.Gen, GoodSegment: cur.Segment, Gen: cur.Gen + 1, FlippedBit: 0}
	for _, s := range sections {
		if s.Kind == segment.KindEv && s.Length > 0 {
			res.Section, res.FlippedByte = s.Kind.String(), s.Offset+s.Length/2
		}
	}
	if res.Section == "" {
		return fail(fmt.Errorf("%s has no events to damage", cur.Segment))
	}
	seg[res.FlippedByte] ^= 1 << res.FlippedBit
	if crc32.Checksum(seg, castagnoli) == cur.SegmentCRC {
		return fail(errors.New("the flipped object has the old checksum"))
	}
	res.Segment = manifest.SegmentName(prefix, res.Gen, sha256.Sum256(seg))
	res.State = manifest.StateName(prefix, res.Gen, sha256.Sum256(state))

	ref := cur
	ref.Gen, ref.Segment, ref.State, ref.CreatedAt = res.Gen, res.Segment, res.State, now().UTC()
	next := m
	next.Current = ref
	next.Previous = append([]manifest.GenRef{cur}, m.Previous...)
	next.Previous = next.Previous[:min(len(next.Previous), manifest.MaxPrevious)]
	next.UpdatedAt = ref.CreatedAt
	if err := next.Validate(); err != nil {
		return fail(err)
	}
	if dryRun {
		return res, nil
	}
	for _, o := range []struct {
		name string
		b    []byte
	}{{res.Segment, seg}, {res.State, state}} {
		if err := createOnce(ctx, dst, o.name, o.b); err != nil {
			return fail(err)
		}
		log.Info("uploaded", "object", o.name, "bytes", len(o.b))
	}
	if err := manifest.Commit(ctx, dst, manifest.Name(prefix), next, objGen); err != nil {
		return fail(err)
	}
	res.Committed = true
	log.Warn("corrupt generation committed", "gen", res.Gen, "segment", res.Segment, "good_gen", res.GoodGen)
	return res, nil
}
