package main

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
)

// runCut copies the first -records MRT records of a (possibly bzip2) file,
// decompressed and byte-for-byte, into -out. It is how the test fixtures in
// internal/mrt/testdata were cut.
func runCut(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("cut", flag.ContinueOnError)
	in := fs.String("in", "", "input MRT file (.bz2 or plain)")
	out := fs.String("out", "", "output file (plain MRT)")
	records := fs.Int("records", 300, "number of records to copy")
	maxBytes := fs.Int64("max-bytes", 0, "stop before exceeding this many bytes (0 = no limit)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *in == "" || *out == "" {
		return errors.New("cut: -in and -out are required")
	}
	r, err := mrt.Open(*in)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }() // read-only
	var buf []byte
	hdr := make([]byte, 12)
	n := 0
	for n < *records {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("cut: %w", err)
		}
		if _, err := io.ReadFull(r, hdr); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("cut: header: %w", err)
		}
		l := binary.BigEndian.Uint32(hdr[8:12])
		if l > mrt.MaxRecordBytes {
			return fmt.Errorf("cut: record %d: %w", n, mrt.ErrRecordTooLarge)
		}
		rec := make([]byte, 12+int(l))
		copy(rec, hdr)
		if _, err := io.ReadFull(r, rec[12:]); err != nil {
			return fmt.Errorf("cut: body: %w", err)
		}
		if *maxBytes > 0 && int64(len(buf)+len(rec)) > *maxBytes {
			break
		}
		buf = append(buf, rec...)
		n++
	}
	if err := os.WriteFile(*out, buf, 0o644); err != nil { //nolint:gosec // test fixture, public data
		return fmt.Errorf("cut: %w", err)
	}
	_, err = fmt.Fprintf(stdout, "wrote %d records, %d bytes to %s\n", n, len(buf), *out)
	return err
}
