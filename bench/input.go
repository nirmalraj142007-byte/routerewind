// Package bench holds the benchmark harness: the saved inputs that
// `rrtool benchprep` writes to RR_BENCH_DIR, the registry of structures every
// benchmark and `rrtool latency` builds from them, and the benchmarks
// themselves (bench_test.go).
//
// Every structure is built from the same Input (one Change stream and set
// table per size) and queried with the same saved query file.
package bench

import (
	"bufio"
	"encoding/gob"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/querygen"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// Query mixes. Headline is the pre-registered 70/20/10 mix; Miss is the
// supplementary miss-heavy mix, always labelled as such.
const (
	MixHeadline = "headline"
	MixMiss     = "miss"
)

// Seed and Queries are the recorded query-file parameters.
const (
	Seed    = 42
	Queries = 1_000_000
)

// EnvDir names the environment variable holding the inputs' directory.
const EnvDir = "RR_BENCH_DIR"

// Input is one size's benchmark input: the reduced window and what B3 needs.
type Input struct {
	Days      int
	From      string // first day, YYYY-MM-DD
	Collector string
	Peers     int
	Base, End int64 // window [Base, End), Unix seconds

	Changes []reduce.Change // as the reducer emitted them, baseline included
	Sets    [][]uint32      // set id -> sorted ASNs; 0 is the empty set

	// Daily holds B3's snapshots: per UTC day, the dump the Daily (CAIDA)
	// rule chose among the day's dumps, as read with the same peers. Their
	// set ids are Sets' ids.
	Daily []Snapshot
}

// Snapshot is one dump's table: Prefixes[i] has origin set Sets[i].
type Snapshot struct {
	At       int64
	Dump     string // file name
	Prefixes []netip.Prefix
	Sets     []uint32
}

// Size names a size as benchmarks do: "1d".
func Size(days int) string { return strconv.Itoa(days) + "d" }

// ParseSize reads "7d" or "7".
func ParseSize(s string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
	if err != nil || n < 1 {
		return 0, fmt.Errorf("bench: bad size %q", s)
	}
	return n, nil
}

// ParseSizes reads "1,3,7".
func ParseSizes(s string) ([]int, error) {
	var out []int
	for f := range strings.SplitSeq(s, ",") {
		n, err := ParseSize(strings.TrimSpace(f))
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

// InputPath and QueryPath are where a size's files live in dir.
func InputPath(dir string, days int) string {
	return filepath.Join(dir, "input-"+Size(days)+".gob")
}

// QueryPath is the query file of a mix and size.
func QueryPath(dir, mix string, days int) string {
	if mix == MixHeadline {
		return filepath.Join(dir, "queries-"+Size(days)+".bin")
	}
	return filepath.Join(dir, "queries-"+mix+"-"+Size(days)+".bin")
}

// ErrNoInput says a size has not been prepared.
var ErrNoInput = errors.New("bench: no input")

// Save writes in to path atomically.
func Save(path string, in *Input) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("bench: save: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("bench: save: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	bw := bufio.NewWriterSize(tmp, 1<<20)
	if err := gob.NewEncoder(bw).Encode(in); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("bench: save: %w", err)
	}
	if err := errors.Join(bw.Flush(), tmp.Sync(), tmp.Close()); err != nil {
		return fmt.Errorf("bench: save: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("bench: save: %w", err)
	}
	return nil
}

// Load reads a size's input from dir; errors.Is(err, ErrNoInput) when the
// size has not been prepared.
func Load(dir string, days int) (*Input, error) {
	path := InputPath(dir, days)
	f, err := os.Open(path) //nolint:gosec // operator-supplied benchmark directory
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w for size=%s in %s (run `rrtool benchprep -sizes %d -out %s`)", ErrNoInput, Size(days), dir, days, dir)
	}
	if err != nil {
		return nil, fmt.Errorf("bench: load: %w", err)
	}
	defer func() { _ = f.Close() }() // read-only
	var in Input
	if err := gob.NewDecoder(bufio.NewReaderSize(f, 1<<20)).Decode(&in); err != nil {
		return nil, fmt.Errorf("bench: load %s: %w", path, err)
	}
	if in.Days != days {
		return nil, fmt.Errorf("bench: %s holds %d days, not %d", path, in.Days, days)
	}
	return &in, nil
}

// LoadQueries reads a mix's saved queries for a size.
func LoadQueries(dir, mix string, days int) ([]oracle.Query, int64, error) {
	path := QueryPath(dir, mix, days)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, 0, fmt.Errorf("%w: no %s queries for size=%s in %s", ErrNoInput, mix, Size(days), dir)
	}
	qs, seed, err := querygen.Load(path)
	if err != nil {
		return nil, 0, fmt.Errorf("bench: %w", err)
	}
	if len(qs) == 0 {
		return nil, 0, fmt.Errorf("bench: %s holds no queries", path)
	}
	return qs, seed, nil
}
