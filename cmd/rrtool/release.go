package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/bench"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/querygen"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
	"github.com/nirmalraj142007-byte/routerewind/internal/version"
)

// Release runs of the differential oracle (R37): the index against the batched
// brute-force oracle, on the whole pinned window or on several days of it.
// Each size writes one raw file, one line per window checked, and rewrites
// results/oracle.txt from the raw files of both.

// releaseChunk is how many queries the oracle takes between progress lines.
// Every query is scanned against every interval either way.
const releaseChunk = 250_000

// The two kinds of release run, and the raw file of each under
// results/raw/oracle.
const (
	rawFull = "release-full-local.txt"
	rawDay  = "release-1d-local.txt"
)

// releaseRun is one window checked.
type releaseRun struct {
	from, to   time.Time
	seed       uint64
	e, p, n    int
	mismatches int
	oracleWall time.Duration
	indexWall  time.Duration
	totalWall  time.Duration // reduction, builds, queries and comparison
}

// releaseDays picks days distinct days of the window's span, spread evenly from
// its first to its last.
func releaseDays(from, to time.Time, days int) ([]time.Time, error) {
	span := int(to.Sub(from) / (24 * time.Hour))
	if days < 1 || days > span {
		return nil, fmt.Errorf("-days %d: the window has %d days", days, span)
	}
	out := []time.Time{from}
	for i := 1; i < days; i++ {
		out = append(out, from.AddDate(0, 0, i*(span-1)/(days-1)))
	}
	return out, nil
}

// releaseWindows is what -size and -days ask for.
func releaseWindows(o oracleOpts) ([][2]time.Time, int, error) {
	size, err := bench.ParseSize(o.size)
	if err != nil {
		return nil, 0, err
	}
	from, to, err := lockWindow(o.lock, o.window)
	if err != nil {
		return nil, 0, err
	}
	starts, err := releaseDays(from, to.AddDate(0, 0, 1-size), o.days)
	if err != nil {
		return nil, 0, err
	}
	out := make([][2]time.Time, len(starts))
	for i, s := range starts {
		out[i] = [2]time.Time{s, s.AddDate(0, 0, size)}
	}
	return out, size, nil
}

func runOracleRelease(ctx context.Context, o oracleOpts, stdout io.Writer, log *slog.Logger) error {
	windows, size, err := releaseWindows(o)
	if err != nil {
		return fmt.Errorf("oracle: %w", err)
	}
	name := rawFull
	switch {
	case size == 1:
		name = rawDay
	case o.days != 1:
		return errors.New("oracle: -days goes with -size 1d")
	}
	peers, err := loadPeers(o.reduce.peersPath)
	if err != nil {
		return err
	}
	dir := filepath.Join(o.reduce.out, "raw", "oracle")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("oracle: %w", err)
	}
	path := filepath.Join(dir, name)
	sha, _ := version.Revision()
	commit := cmp.Or(sha, "unrecorded")
	mismatches := 0
	for i, w := range windows {
		seed := o.seed + uint64(i) //nolint:gosec // small
		lines, err := readReleaseLines(path)
		if err != nil {
			return fmt.Errorf("oracle: %w", err)
		}
		at := slices.IndexFunc(lines, func(f releaseFields) bool {
			return f["from"] == w[0].Format("2006-01-02") && f["to"] == w[1].Format("2006-01-02")
		})
		if o.resume && at >= 0 && commit != "unrecorded" && lines[at].matches(commit, o.align, o.n, seed) {
			// A finished window is not run again, whatever it found.
			m, err := strconv.Atoi(lines[at]["mismatches"])
			if err != nil {
				return fmt.Errorf("oracle: %s: %w", path, err)
			}
			mismatches += m
			log.Info("oracle release: window already done, skipped", "from", lines[at]["from"], "days", size, "mismatches", m)
			continue
		}
		log.Info("oracle release: window", "run", i+1, "of", len(windows), "from", w[0].Format("2006-01-02"), "days", size, "align", o.align)
		r, err := releaseOne(ctx, o, w[0], w[1], seed, peers, stdout, log)
		if err != nil {
			return err
		}
		mismatches += r.mismatches
		line := releaseLine(r, o.workers, o.align, commit)

		// Saved after every window, so a stopped run can resume.
		if at >= 0 {
			lines[at] = parseReleaseLine(line)
		} else {
			lines = append(lines, parseReleaseLine(line))
		}
		var sb strings.Builder
		sb.WriteString(bench.Header() + "\n")
		for _, f := range lines {
			sb.WriteString(f["line"] + "\n")
		}
		if err := writeFileAtomic(path, sb.String()); err != nil {
			return fmt.Errorf("oracle: %w", err)
		}
		if _, err := io.WriteString(stdout, line); err != nil {
			return fmt.Errorf("oracle: %w", err)
		}
		if err := writeOracleSummary(o.reduce.out); err != nil {
			return fmt.Errorf("oracle: %w", err)
		}
	}
	if err := writeOracleSummary(o.reduce.out); err != nil {
		return fmt.Errorf("oracle: %w", err)
	}
	if mismatches > 0 {
		return fmt.Errorf("oracle: %d answers differ", mismatches)
	}
	return nil
}

// releaseOne reduces [from, to) from the raw files, builds the index and the
// oracle from the same Changes and compares their answers to n queries.
func releaseOne(ctx context.Context, o oracleOpts, from, to time.Time, seed uint64, peers []mrt.PeerKey, stdout io.Writer, log *slog.Logger) (releaseRun, error) {
	began := time.Now()
	run := releaseRun{from: from, to: to, seed: seed, n: o.n}
	ro := o.reduce
	ro.day = from.Format("2006-01-02")
	if o.decoders > 0 {
		var stop func()
		ro, stop = prefetchReduce(ctx, ro, from, to, peers, o.decoders)
		defer stop()
	}
	var changes []reduce.Change
	res, in, err := reduceWindow(ctx, ro, from, to, peers, func(c reduce.Change) { changes = append(changes, c) }, log)
	if err != nil {
		return run, err
	}
	// A window with a hole would be a smaller check than the line says.
	if n := len(res.MissingFiles) + len(res.SkippedDumps); n > 0 {
		return run, fmt.Errorf("oracle: %d input files are missing or unreadable: %v %v", n, res.MissingFiles, res.SkippedDumps)
	}
	sets := make([][]uint32, in.Len())
	for i := range sets {
		sets[i] = in.Set(uint32(i)) //nolint:gosec // set ids are uint32
	}
	base, end := res.start.Unix(), res.end.Unix()
	ix, err := index.Build(base, end, changes, sets, nil)
	if err != nil {
		return run, fmt.Errorf("oracle: %w", err)
	}
	run.e, run.p = len(ix.Ev), len(ix.Prefixes)
	qs, err := querygen.Differential(seed, base, end, changes, o.n)
	if err != nil {
		return run, fmt.Errorf("oracle: %w", err)
	}
	iv := oracle.FromChanges(end, changes)
	log.Info("oracle release: built", "events", run.e, "prefixes", run.p, "intervals", len(iv), "queries", len(qs),
		"after", time.Since(began).Round(time.Second).String())

	for lo := 0; lo < len(qs); lo += releaseChunk {
		chunk := qs[lo:min(lo+releaseChunk, len(qs))]
		t := time.Now()
		want, err := oracle.LookupBatch(ctx, iv, chunk, o.workers)
		if err != nil {
			return run, err
		}
		run.oracleWall += time.Since(t)

		got := make([]index.Result, len(chunk))
		errs := make([]error, len(chunk))
		t = time.Now()
		for i, q := range chunk {
			got[i], errs[i] = ix.Lookup(q.IP, q.T)
		}
		run.indexWall += time.Since(t)

		for i, q := range chunk {
			if errs[i] == nil && sameAnswer(got[i], want[i], sets) {
				continue
			}
			if run.mismatches++; run.mismatches <= 10 {
				msg := fmt.Sprintf("mismatch: window from %s (seed %d): %s at %d: index %+v (err %v), oracle %+v origins %v\n",
					from.Format("2006-01-02"), seed, q.IP, q.T, got[i], errs[i], want[i], sets[want[i].Set])
				if err := errors.Join(appendFile(filepath.Join(o.reduce.out, "raw", "oracle", "release-mismatches-local.txt"), msg),
					writeString(stdout, msg)); err != nil {
					return run, fmt.Errorf("oracle: %w", err)
				}
			}
		}
		log.Info("oracle release: progress", "queries", lo+len(chunk), "of", len(qs), "mismatches", run.mismatches,
			"oracle_wall", run.oracleWall.Round(time.Second).String())
	}
	run.totalWall = time.Since(began)
	return run, nil
}

// releaseLine is one window's line of a raw file: key=value fields.
func releaseLine(r releaseRun, workers int, align, commit string) string {
	return fmt.Sprintf("local · cpu=%s · from=%s · to=%s · align=%s · E=%d · P=%d · n=%d · seed=%d · mismatches=%d · oracle_wall=%s · index_wall=%s · total_wall=%s · workers=%d · GOMAXPROCS=%d · commit=%s · finished=%s\n",
		cpuModel(), r.from.Format("2006-01-02"), r.to.Format("2006-01-02"), align, r.e, r.p, r.n, r.seed, r.mismatches,
		r.oracleWall.Round(time.Millisecond), r.indexWall.Round(time.Millisecond), r.totalWall.Round(time.Second),
		workers, runtime.GOMAXPROCS(0), commit, time.Now().UTC().Format(time.RFC3339))
}

// releaseFields is a window's line of a raw file by key, with the whole line
// under "line".
type releaseFields map[string]string

func parseReleaseLine(line string) releaseFields {
	line = strings.TrimSpace(line)
	f := releaseFields{"line": line}
	for part := range strings.SplitSeq(line, " · ") {
		if k, v, ok := strings.Cut(part, "="); ok {
			f[k] = v
		}
	}
	return f
}

// matches reports whether the line is of this very check.
func (f releaseFields) matches(commit, align string, n int, seed uint64) bool {
	return f["commit"] == commit && f["align"] == align && f["n"] == strconv.Itoa(n) && f["seed"] == strconv.FormatUint(seed, 10)
}

// readReleaseLines reads a raw file's window lines; a missing file has none.
func readReleaseLines(path string) ([]releaseFields, error) {
	b, err := os.ReadFile(path) //nolint:gosec // operator-supplied results directory
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []releaseFields
	for line := range strings.Lines(string(b)) {
		if f := parseReleaseLine(line); f["mismatches"] != "" { // not the machine header
			out = append(out, f)
		}
	}
	return out, nil
}

// writeFileAtomic replaces path so that it holds the old or the new content,
// also after a power cut.
func writeFileAtomic(path, content string) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }() // gone already after the rename
	_, werr := f.WriteString(content)
	if err := errors.Join(werr, f.Chmod(0o644), f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// releaseTotal adds up the windows of one raw file.
type releaseTotal struct {
	windows, n, mismatches int
	oracleWall, totalWall  time.Duration
	seeds                  []string
	cpus                   map[string]bool
}

func readReleaseRaw(path string) (releaseTotal, error) {
	t := releaseTotal{cpus: map[string]bool{}}
	lines, err := readReleaseLines(path)
	if err != nil {
		return t, err
	}
	for _, f := range lines {
		n, errN := strconv.Atoi(f["n"])
		m, errM := strconv.Atoi(f["mismatches"])
		ow, errO := time.ParseDuration(f["oracle_wall"])
		tw, errT := time.ParseDuration(f["total_wall"])
		if err := errors.Join(errN, errM, errO, errT); err != nil {
			return t, fmt.Errorf("%s: %w", path, err)
		}
		t.windows++
		t.n += n
		t.mismatches += m
		t.oracleWall += ow
		t.totalWall += tw
		t.seeds = append(t.seeds, f["seed"])
		t.cpus[f["cpu"]] = true
	}
	return t, nil
}

// writeOracleSummary rewrites results/oracle.txt from the raw files.
func writeOracleSummary(out string) error {
	full, err := readReleaseRaw(filepath.Join(out, "raw", "oracle", rawFull))
	if err != nil {
		return err
	}
	day, err := readReleaseRaw(filepath.Join(out, "raw", "oracle", rawDay))
	if err != nil {
		return err
	}
	cpus := map[string]bool{}
	maps.Copy(cpus, full.cpus)
	maps.Copy(cpus, day.cpus)
	part := func(name string, t releaseTotal) string {
		if t.windows == 0 {
			return name + " not run"
		}
		return fmt.Sprintf("%s n=%d mismatches=%d wall=%s", name, t.n, t.mismatches, t.oracleWall.Round(time.Second))
	}
	seeds := func(t releaseTotal) string { return cmp.Or(strings.Join(t.seeds, ","), "none") }
	s := fmt.Sprintf("local · %s · %s · %s · seeds=full:%s;1-day:%s\n",
		strings.Join(slices.Sorted(maps.Keys(cpus)), " + "), part("full-size", full), part("1-day", day), seeds(full), seeds(day))
	s += "\nDumps aligned as ingest applies them (-align ingest). wall = time in the batched brute-force oracle. Total wall, with reduction from the raw files, index build, lookups and comparison: " +
		fmt.Sprintf("full-size %s, 1-day %s (%d windows).\n", full.totalWall.Round(time.Second), day.totalWall.Round(time.Second), day.windows)
	s += "Raw, one line per window: results/raw/oracle/" + rawFull + ", results/raw/oracle/" + rawDay + ".\n"
	return os.WriteFile(filepath.Join(out, "oracle.txt"), []byte(s), 0o644) //nolint:gosec // committed evidence
}

func writeString(w io.Writer, s string) error {
	_, err := io.WriteString(w, s)
	return err
}

func appendFile(path, s string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644) //nolint:gosec // committed evidence
	if err != nil {
		return err
	}
	_, werr := f.WriteString(s)
	return errors.Join(werr, f.Sync(), f.Close())
}
