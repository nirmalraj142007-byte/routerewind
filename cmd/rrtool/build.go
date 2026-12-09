package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
	"github.com/nirmalraj142007-byte/routerewind/internal/segment"
)

// buildGen is the generation of a segment built from nothing.
const buildGen = 1

type buildOpts struct {
	reduce   reduceOpts
	from, to time.Time
	out      string
}

func parseBuildFlags(args []string) (buildOpts, error) {
	o := buildOpts{reduce: reduceOpts{initRIB: true, resync: true}}
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	fs.StringVar(&o.reduce.root, "root", "data/raw", "raw data root")
	fs.StringVar(&o.reduce.collector, "collector", "route-views2", "RouteViews collector")
	fs.StringVar(&o.reduce.peersPath, "peers", "data/peers.json", "path to peers JSON file")
	from := fs.String("from", "", "start of the window, RFC 3339 (required)")
	to := fs.String("to", "", "end of the window (exclusive), RFC 3339 (required)")
	fs.StringVar(&o.out, "out", "", "segment file to write (required)")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("build: unexpected arguments: %v", fs.Args())
	}
	if o.out == "" {
		return o, errors.New("build: -out is required")
	}
	for _, f := range []struct {
		name, value string
		t           *time.Time
	}{{"-from", *from, &o.from}, {"-to", *to, &o.to}} {
		t, err := time.Parse(time.RFC3339, f.value)
		if err != nil {
			return o, fmt.Errorf("build: %s: %w", f.name, err)
		}
		*f.t = t.UTC()
	}
	if !o.from.Before(o.to) {
		return o, fmt.Errorf("build: empty window: from %s, to %s", *from, *to)
	}
	return o, nil
}

// runBuild reduces a window, builds its index and writes it as a segment.
func runBuild(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	o, err := parseBuildFlags(args)
	if err != nil {
		return err
	}
	peers, err := loadPeers(o.reduce.peersPath)
	if err != nil {
		return err
	}
	var changes []reduce.Change
	res, in, err := reduceWindow(ctx, o.reduce, o.from, o.to, peers, func(c reduce.Change) { changes = append(changes, c) }, log)
	if err != nil {
		return err
	}
	sets := make([][]uint32, in.Len())
	for i := range sets {
		sets[i] = in.Set(uint32(i)) //nolint:gosec // set ids are uint32
	}
	ix, err := index.Build(res.start.Unix(), res.end.Unix(), changes, sets, res.gaps)
	if err != nil {
		return fmt.Errorf("build: %w", err)
	}

	m := segment.Meta{Gen: buildGen, CodeVersion: codeVersion(log)}
	sum, size, sections, err := writeSegment(o.out, ix, m)
	if err != nil {
		return err
	}
	var sb strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&sb, format, a...) }
	p("build: local · %s · %s from %s to %s, %d peers\n", res.CPU, res.Collector, res.From, res.To, res.Peers)
	p("gen:     %d\n", m.Gen)
	p("code:    %s\n", hex.EncodeToString(m.CodeVersion[:]))
	p("E:       %d\n", len(ix.Ev))
	p("P:       %d\n", len(ix.Prefixes))
	p("gaps:    %d\n", len(ix.Gaps))
	v4, v6 := ix.Depth()
	p("depth:   %d (IPv4), %d (IPv6): longest parent chain, prefixes a Lookup walks at most\n", v4, v6)
	for _, s := range sections {
		p("  %-9s %d bytes\n", s.Kind, s.Length)
	}
	p("total:   %d bytes\n", size)
	p("sha256:  %s\n", hex.EncodeToString(sum[:6]))
	p("wrote:   %s\n", o.out)
	if _, err := io.WriteString(stdout, sb.String()); err != nil {
		return fmt.Errorf("build: %w", err)
	}
	return nil
}

// writeSegment writes the segment next to path and then renames it, so that
// path never holds part of one. It returns the sections as read back.
func writeSegment(path string, ix *index.Index, m segment.Meta) (sum [32]byte, size int64, sections []segment.Section, err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // public data, read by the server as another user
		return sum, 0, nil, fmt.Errorf("build: %w", err)
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return sum, 0, nil, fmt.Errorf("build: %w", err)
	}
	defer func() {
		if err != nil {
			_ = f.Close()           // the first error counts
			_ = os.Remove(f.Name()) // best effort
		}
	}()
	if sum, size, err = segment.Write(f, ix, m); err != nil {
		return sum, size, nil, fmt.Errorf("build: %w", err)
	}
	if sections, err = segment.Sections(f, size); err != nil {
		return sum, size, nil, fmt.Errorf("build: read back: %w", err)
	}
	if err = errors.Join(f.Chmod(0o644), f.Sync(), f.Close()); err != nil {
		return sum, size, nil, fmt.Errorf("build: %w", err)
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return sum, size, nil, fmt.Errorf("build: %w", err)
	}
	return sum, size, sections, nil
}

// codeVersion returns the git SHA this binary was built from; zero when it is
// not known or the tree had uncommitted changes.
func codeVersion(log *slog.Logger) (v [20]byte) {
	var rev, modified string
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				modified = s.Value
			}
		}
	}
	b, err := hex.DecodeString(rev)
	if err != nil || len(b) != len(v) || modified != "false" {
		log.Warn("code version not recorded", "revision", rev, "modified", modified)
		return v
	}
	copy(v[:], b)
	return v
}
