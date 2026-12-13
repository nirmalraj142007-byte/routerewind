package main

// rrtool publish: publish the current generation of a local store (a backfill
// built with `ingest full` into RR_STORE=dir) to the cloud bucket as the
// bucket's next generation.
//
//	rrtool publish -from-dir data/store -prefix prod [-bucket NAME | -to-dir DIR] [-dry-run]
//
// The segment and the reducer state each record their generation, which the
// server checks against the manifest, so they are not copied byte for byte:
// both are loaded (checksums, Validate), re-stamped with the bucket's next
// generation and written again. The round trip is checked: the re-stamped
// segment loads to an index with the same SHA-256 (which leaves out the
// generation) and the state re-encodes to the original bytes. The objects are
// created under new names (store.Create: never overwrite), then the manifest
// is committed with compare-and-swap at the object generation it was read at.
// A scheduled job that commits in between makes the commit fail; run again.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"os"
	"slices"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/manifest"
	"github.com/nirmalraj142007-byte/routerewind/internal/segment"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

type publishOpts struct {
	fromDir, prefix, bucket, toDir string
	dryRun                         bool
}

func runPublish(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	var o publishOpts
	fs := flag.NewFlagSet("publish", flag.ContinueOnError)
	fs.StringVar(&o.fromDir, "from-dir", "data/store", "local store root holding the generation to publish")
	fs.StringVar(&o.prefix, "prefix", "prod", "environment prefix, the same in both stores")
	fs.StringVar(&o.bucket, "bucket", os.Getenv("RR_BUCKET"), "destination bucket (default $RR_BUCKET, else BUCKET in .env.gcp)")
	fs.StringVar(&o.toDir, "to-dir", "", "destination directory store instead of a bucket (tests, rehearsal)")
	fs.BoolVar(&o.dryRun, "dry-run", false, "verify and re-stamp, but write nothing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("publish: unexpected arguments %v", fs.Args())
	}
	src, err := store.NewDir(o.fromDir)
	if err != nil {
		return err
	}
	var dst store.Store
	switch {
	case o.toDir != "":
		d, err := store.NewDir(o.toDir)
		if err != nil {
			return err
		}
		dst = d
	default:
		if o.bucket == "" {
			o.bucket = envFileValue(".env.gcp", "BUCKET")
		}
		if o.bucket == "" {
			return errors.New("publish: no destination: -bucket, $RR_BUCKET, BUCKET in .env.gcp or -to-dir")
		}
		g, err := store.NewGCS(ctx, o.bucket)
		if err != nil {
			return err
		}
		defer func() { _ = g.Close() }()
		dst = g
	}
	res, err := publish(ctx, src, dst, o.prefix, o.dryRun, time.Now, log)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "published generation %d (from local generation %d): %s, %s; window ends %s; %d changes; manifest object generation %d -> committed\n",
		res.gen, res.localGen, res.segment, res.state, res.cursor.Format(time.RFC3339), res.changes, res.expectGen)
	if o.dryRun {
		_, err = fmt.Fprintln(stdout, "dry run: nothing written")
	}
	return err
}

type publishResult struct {
	gen, localGen  uint64
	segment, state string
	cursor         time.Time
	changes        int64
	expectGen      int64
}

func publish(ctx context.Context, src, dst store.Store, prefix string, dryRun bool, now func() time.Time, log *slog.Logger) (publishResult, error) {
	var res publishResult
	local, _, err := manifest.Read(ctx, src, manifest.Name(prefix))
	if err != nil {
		return res, fmt.Errorf("publish: local manifest: %w", err)
	}
	if local.Current.Gen == 0 {
		return res, fmt.Errorf("publish: no generation in the local store under %q", prefix)
	}
	cur := local.Current
	res.localGen, res.cursor, res.changes = cur.Gen, local.InputCursor.Time, cur.ChangesIndexed

	segBytes, err := readChecked(ctx, src, cur.Segment, cur.SegmentCRC)
	if err != nil {
		return res, err
	}
	if sum := sha256.Sum256(segBytes); hex.EncodeToString(sum[:]) != cur.SHA256 {
		return res, fmt.Errorf("publish: %s: SHA-256 %x, manifest says %s", cur.Segment, sum, cur.SHA256)
	}
	ix, _, err := segment.Load(ctx, bytes.NewReader(segBytes), int64(len(segBytes)))
	if err != nil {
		return res, fmt.Errorf("publish: load %s: %w", cur.Segment, err)
	}
	if err := ix.Validate(); err != nil {
		return res, fmt.Errorf("publish: %s: %w", cur.Segment, err)
	}
	if ix.Gen != cur.Gen {
		return res, fmt.Errorf("publish: %s holds generation %d, the manifest names %d", cur.Segment, ix.Gen, cur.Gen)
	}
	stBytes, err := readChecked(ctx, src, cur.State, cur.StateCRC)
	if err != nil {
		return res, err
	}
	state, err := segment.LoadState(ctx, bytes.NewReader(stBytes), int64(len(stBytes)))
	if err != nil {
		return res, fmt.Errorf("publish: load %s: %w", cur.State, err)
	}
	var again bytes.Buffer
	if _, _, err := segment.WriteState(&again, state, cur.Gen); err != nil {
		return res, fmt.Errorf("publish: re-encode state: %w", err)
	}
	if !bytes.Equal(again.Bytes(), stBytes) {
		return res, fmt.Errorf("publish: %s does not re-encode to its own bytes", cur.State)
	}
	log.Info("local generation verified", "gen", cur.Gen, "prefixes", len(ix.Prefixes), "events", len(ix.Ev),
		"window", fmt.Sprintf("%s..%s", time.Unix(ix.Base, 0).UTC().Format(time.RFC3339), time.Unix(ix.End, 0).UTC().Format(time.RFC3339)))

	remote, expectGen, err := manifest.Read(ctx, dst, manifest.Name(prefix))
	if err != nil {
		return res, fmt.Errorf("publish: destination manifest: %w", err)
	}
	if remote.Current.Gen != 0 && (remote.Collector != local.Collector || !slices.Equal(remote.Peers, local.Peers)) {
		return res, fmt.Errorf("publish: destination lineage is collector %q with %d peers, local is %q with %d: refusing to mix",
			remote.Collector, len(remote.Peers), local.Collector, len(local.Peers))
	}
	gen := remote.Current.Gen + 1
	res.gen, res.expectGen = gen, expectGen
	wantSum := ix.SHA256()

	var code [20]byte
	if b, err := hex.DecodeString(local.CodeVersion); err == nil && len(b) == len(code) {
		copy(code[:], b)
	}
	ix.Gen = gen
	var seg bytes.Buffer
	segSum, _, err := segment.Write(&seg, ix, segment.Meta{Gen: gen, CodeVersion: code})
	if err != nil {
		return res, fmt.Errorf("publish: write segment: %w", err)
	}
	back, _, err := segment.Load(ctx, bytes.NewReader(seg.Bytes()), int64(seg.Len()))
	if err != nil {
		return res, fmt.Errorf("publish: reload re-stamped segment: %w", err)
	}
	if back.Gen != gen || back.SHA256() != wantSum {
		return res, fmt.Errorf("publish: re-stamped segment differs from the local one (gen %d)", back.Gen)
	}
	var stb bytes.Buffer
	stSum, _, err := segment.WriteState(&stb, state, gen)
	if err != nil {
		return res, fmt.Errorf("publish: write state: %w", err)
	}
	res.segment, res.state = manifest.SegmentName(prefix, gen, segSum), manifest.StateName(prefix, gen, stSum)

	ref := cur
	ref.Gen, ref.Segment, ref.State = gen, res.segment, res.state
	ref.SegmentCRC = crc32.Checksum(seg.Bytes(), castagnoli)
	ref.StateCRC = crc32.Checksum(stb.Bytes(), castagnoli)
	ref.SHA256 = hex.EncodeToString(segSum[:])
	m := local
	m.Current = ref
	m.Previous = nil
	if remote.Current.Gen != 0 {
		m.Previous = append([]manifest.GenRef{remote.Current}, remote.Previous...)
		m.Previous = m.Previous[:min(len(m.Previous), manifest.MaxPrevious)]
	}
	m.UpdatedAt = now().UTC()
	if err := m.Validate(); err != nil {
		return res, fmt.Errorf("publish: %w", err)
	}
	if dryRun {
		return res, nil
	}

	for _, o := range []struct {
		name string
		b    []byte
	}{{res.segment, seg.Bytes()}, {res.state, stb.Bytes()}} {
		if err := createOnce(ctx, dst, o.name, o.b); err != nil {
			return res, err
		}
		log.Info("uploaded", "object", o.name, "bytes", len(o.b))
	}
	if err := manifest.Commit(ctx, dst, manifest.Name(prefix), m, expectGen); err != nil {
		if errors.Is(err, store.ErrPrecondition) {
			return res, fmt.Errorf("publish: the manifest moved since it was read at object generation %d (a job committed); run again: %w", expectGen, err)
		}
		return res, fmt.Errorf("publish: commit: %w", err)
	}
	return res, nil
}

// readChecked reads an object and checks its CRC-32C.
func readChecked(ctx context.Context, st store.Store, name string, crc uint32) ([]byte, error) {
	b, _, err := st.Read(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("publish: read %s: %w", name, err)
	}
	if got := crc32.Checksum(b, castagnoli); got != crc {
		return nil, fmt.Errorf("publish: %s: CRC-32C %08x, manifest says %08x", name, got, crc)
	}
	return b, nil
}

// createOnce creates name with b; an object already there with the same
// bytes (a retried publish) is accepted.
func createOnce(ctx context.Context, st store.Store, name string, b []byte) error {
	_, err := st.Create(ctx, name, bytes.NewReader(b))
	if errors.Is(err, store.ErrExists) {
		have, _, rerr := st.Read(ctx, name)
		if rerr == nil && bytes.Equal(have, b) {
			return nil
		}
		return fmt.Errorf("publish: %s exists with other bytes: %w", name, err)
	}
	if err != nil {
		return fmt.Errorf("publish: create %s: %w", name, err)
	}
	return nil
}

// envFileValue returns KEY's value from a KEY=VALUE file such as .env.gcp, or
// "" when the file or the key is missing.
func envFileValue(path, key string) string {
	b, err := os.ReadFile(path) //nolint:gosec // a developer's own config file
	if err != nil {
		return ""
	}
	for _, line := range bytes.Split(b, []byte("\n")) {
		k, v, ok := bytes.Cut(bytes.TrimSpace(line), []byte("="))
		if ok && string(bytes.TrimPrefix(k, []byte("export "))) == key {
			return string(bytes.Trim(v, `"'`))
		}
	}
	return ""
}
