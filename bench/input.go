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
	"slices"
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
	var in Input
	if err := decodeInput(dir, days, &in); err != nil {
		return nil, err
	}
	return &in, checkDays(dir, in.Days, days)
}

// stream is Input without Daily. gob matches fields by name and skips the
// ones the receiver lacks, so decoding into it never holds B3's snapshots.
type stream struct {
	Days      int
	From      string
	Collector string
	Peers     int
	Base, End int64
	Changes   []reduce.Change
	Sets      [][]uint32
}

// LoadStream is Load without B3's daily snapshots (Daily is nil). At 28 days
// they are 28 tables of about a million prefixes, more than everything else in
// the input, and only B3 reads them; see LoadDaily.
func LoadStream(dir string, days int) (*Input, error) {
	var s stream
	if err := decodeInput(dir, days, &s); err != nil {
		return nil, err
	}
	return &Input{Days: s.Days, From: s.From, Collector: s.Collector, Peers: s.Peers, Base: s.Base, End: s.End, Changes: s.Changes, Sets: s.Sets},
		checkDays(dir, s.Days, days)
}

// LoadDaily reads only B3's daily snapshots of a size.
func LoadDaily(dir string, days int) ([]Snapshot, error) {
	var d struct {
		Days  int
		Daily []Snapshot
	}
	if err := decodeInput(dir, days, &d); err != nil {
		return nil, err
	}
	return d.Daily, checkDays(dir, d.Days, days)
}

func decodeInput(dir string, days int, into any) error {
	path := InputPath(dir, days)
	f, err := os.Open(path) //nolint:gosec // operator-supplied benchmark directory
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w for size=%s in %s (run `rrtool benchprep -sizes %d -out %s`)", ErrNoInput, Size(days), dir, days, dir)
	}
	if err != nil {
		return fmt.Errorf("bench: load: %w", err)
	}
	defer func() { _ = f.Close() }() // read-only
	if err := gob.NewDecoder(bufio.NewReaderSize(f, 1<<20)).Decode(into); err != nil {
		return fmt.Errorf("bench: load %s: %w", path, err)
	}
	return nil
}

func checkDays(dir string, got, want int) error {
	if got != want {
		return fmt.Errorf("bench: %s holds %d days, not %d", InputPath(dir, want), got, want)
	}
	return nil
}

const daySeconds = 24 * 60 * 60

// Truncate cuts in to its first days days: what benchprep would have reduced
// from those days' raw files. The reducer only looks backwards, so the shorter
// window's change stream is a prefix of the longer one's, and set ids are
// given in stream order, so the ids in that prefix are the same too. Only
// B3's snapshots, interned after the stream, need their extra sets numbered
// again. in is not modified; the result shares its memory.
func Truncate(in *Input, days int) (*Input, error) {
	if days < 1 || days > in.Days {
		return nil, fmt.Errorf("bench: cannot cut %d days from %d", days, in.Days)
	}
	out := *in
	out.Days, out.End, out.Daily = days, in.Base+int64(days)*daySeconds, nil
	n, top := len(in.Changes), uint32(0)
	for i, c := range in.Changes {
		if i > 0 && c.T < in.Changes[i-1].T {
			return nil, fmt.Errorf("bench: change %d goes back in time", i)
		}
		if int64(c.T) >= out.End {
			n = i
			break
		}
		top = max(top, c.Set)
	}
	out.Changes = slices.Clip(in.Changes[:n])
	out.Sets = slices.Clip(in.Sets[:top+1])
	renumbered := make(map[uint32]uint32)
	for _, d := range in.Daily {
		if d.At >= out.End {
			break // by day
		}
		sets := make([]uint32, len(d.Sets))
		for i, s := range d.Sets {
			if s > top {
				id, ok := renumbered[s]
				if !ok {
					id = uint32(len(out.Sets)) //nolint:gosec // at most len(in.Sets)
					renumbered[s] = id
					out.Sets = append(out.Sets, in.Sets[s])
				}
				s = id
			}
			sets[i] = s
		}
		d.Sets = sets
		out.Daily = append(out.Daily, d)
	}
	return &out, nil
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
