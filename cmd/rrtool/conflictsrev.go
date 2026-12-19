package main

// rrtool conflicts-rev: re-issues a served conflicts file as a new revision
// of another generation, unchanged but for its generation and revision, with
// where it came from. For a file written under the wrong generation number
// (conflicts/incident-2018/gen-2.json holds the v2.3 ranking of incident
// index generation 1): the old object stays, the server serves the new one.
//
//	rrtool conflicts-rev -dataset incident-2018 -from gen-2.json -gen 1 -rev 1 -note "..."

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"strings"

	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

func runConflictsRev(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	fs := flag.NewFlagSet("conflicts-rev", flag.ContinueOnError)
	storeDir := fs.String("store", "data/store", "directory store")
	dataset := fs.String("dataset", "", "dataset, e.g. incident-2018")
	from := fs.String("from", "", "object under conflicts/<dataset>/ to re-issue, e.g. gen-2.json")
	gen := fs.Uint64("gen", 0, "index generation the file belongs to")
	rev := fs.Uint64("rev", 0, "new revision (>= 1)")
	note := fs.String("note", "", "why the file is re-issued (kept in the file)")
	bucket := fs.String("bucket", os.Getenv("RR_BUCKET"), "bucket (default $RR_BUCKET, else BUCKET in .env.gcp)")
	upload := fs.Bool("upload", true, "upload the new object to the bucket")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dataset == "" || *from == "" || *gen == 0 || *rev == 0 || strings.TrimSpace(*note) == "" || fs.NArg() > 0 {
		return errors.New("conflicts-rev: -dataset, -from, -gen, -rev >= 1 and -note are required")
	}
	st, err := store.NewDir(*storeDir)
	if err != nil {
		return err
	}
	src := path.Join("conflicts", *dataset, *from)
	b, _, err := st.Read(ctx, src)
	if err != nil {
		return fmt.Errorf("conflicts-rev: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return fmt.Errorf("conflicts-rev: %s: %w", src, err)
	}
	if doc["dataset"] != *dataset {
		return fmt.Errorf("conflicts-rev: %s is of dataset %v, not %q", src, doc["dataset"], *dataset)
	}
	sum := sha256.Sum256(b)
	doc["generation"], doc["revision"] = *gen, *rev
	doc["derived_from"] = map[string]any{"object": src, "sha256": hex.EncodeToString(sum[:]), "note": *note}
	out, err := json.MarshalIndent(doc, "", " ")
	if err != nil {
		return fmt.Errorf("conflicts-rev: %w", err)
	}
	out = append(out, '\n')
	name := conflictsObject(*dataset, *gen, *rev)
	if err := createOnce(ctx, st, name, out); err != nil {
		return err
	}
	objects := []string{path.Join(*storeDir, name)}
	if *upload {
		dst, err := uploadConflicts(ctx, *bucket, name, out)
		if err != nil {
			return err
		}
		objects = append(objects, dst)
	}
	log.Info("conflicts-rev: written", "from", src, "objects", objects)
	_, err = fmt.Fprintf(stdout, "conflicts-rev: %s -> %s\n", src, strings.Join(objects, ", "))
	return err
}
