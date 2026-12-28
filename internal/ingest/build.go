package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/fetch"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/manifest"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
	"github.com/nirmalraj142007-byte/routerewind/internal/segment"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

// Config is what every run needs besides its inputs.
type Config struct {
	Env, Collector string
	Peers          []mrt.PeerKey
	WindowDays     int
	CodeVersion    string // git SHA, hex; recorded in the manifest and the segment header
	// UpdateEvery is how often the collector starts an update file, each
	// covering that long: what coverage gaps are measured against. 0 is
	// DefaultUpdateEvery.
	UpdateEvery time.Duration

	// Now stamps the manifest's audit times (created_at, updated_at); nil is
	// time.Now. No other output depends on the clock.
	Now func() time.Time
	// Log, when nil, is slog.Default().
	Log *slog.Logger

	// Pipeline sizes the concurrent decode pipeline (its Peers are set from
	// Peers). The output does not depend on it.
	Pipeline PipelineConfig
	// Sequential decodes one file at a time (RunSequential): the reference
	// the pipeline is tested against.
	Sequential bool
	// FailAt injects a failure for the failure tests (scripts/fail): with
	// FailAfterSegmentUpload a run panics once its segment and state objects
	// are written, before the manifest commit (F1). Any other value,
	// including "", does nothing. cmd/ingest sets it from RR_FAIL_AT.
	FailAt string
	// MaxSpan, when > 0, bounds how far one Incremental run advances the
	// window: upTo is cut to the current window's end + MaxSpan, so a job
	// that has fallen days behind catches up over several runs, each inside
	// the job's timeout, instead of timing out on all of it.
	MaxSpan time.Duration
}

func (c *Config) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

func (c *Config) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}

func (c *Config) window() time.Duration { return time.Duration(c.WindowDays) * 24 * time.Hour }

func (c *Config) updateEvery() time.Duration {
	if c.UpdateEvery > 0 {
		return c.UpdateEvery
	}
	return DefaultUpdateEvery
}

// FailAfterSegmentUpload is the Config.FailAt value of failure test F1.
const FailAfterSegmentUpload = "after_segment_upload"

// Result is what a run did.
type Result struct {
	Gen              uint64        `json:"gen"`
	ChangesIndexed   int64         `json:"changes_indexed"`   // events in the published index
	UpdatesProcessed int64         `json:"updates_processed"` // listed peers' announcements and withdrawals this run applied
	DecodeErrors     int           `json:"decode_errors"`     // update records that failed to decode, plus one per update file cut off
	BytesWritten     int64         `json:"bytes_written"`     // segment + state + manifest
	Duration         time.Duration `json:"duration_ns"`
	LostRace         bool          `json:"lost_race"` // another run committed first; nothing published
	Files            int           `json:"files"`     // input files applied
	Segment          string        `json:"segment,omitempty"`
	State            string        `json:"state,omitempty"`
	UpTo             time.Time     `json:"up_to"`             // the published window's end
	Deleted          []string      `json:"deleted,omitempty"` // objects of old or orphaned generations removed
}

// ErrUpToDate is returned (wrapped) by Incremental when upTo is not after the
// current window's end: there is nothing to add. A retried or duplicate job
// run that finds its work already published gets it.
var ErrUpToDate = errors.New("nothing new: the window already ends at or after -upto")

// castagnoli is the CRC-32C table of the manifest's object checksums.
var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// Full builds a generation from nothing over [from, to) (blueprint §6 step 1):
// the reducer starts from the first table dump at or after from (R11), applies
// the update files from that dump on and resyncs at every later dump, then the
// index is built, cut to the retention window, written with its reducer state
// and committed with the manifest.
//
// On an empty store that is generation 1, committed at object generation 0.
// On one with a manifest it is the next generation after the current one,
// committed at the manifest's object generation: a backfill replaces the
// lineage, and the next Incremental continues from it. The previous
// generations stay named as such until they age out. Two runs racing are
// settled by the commit (LostRace).
func Full(ctx context.Context, cfg Config, src Source, st store.Store, from, to time.Time) (Result, error) {
	began := time.Now()
	if err := checkConfig(cfg); err != nil {
		return Result{}, err
	}
	prev, objGen, err := manifest.Read(ctx, st, manifest.Name(cfg.Env))
	if err != nil {
		return Result{}, fmt.Errorf("ingest: full: %w", err)
	}
	listed, err := src.Files(ctx, from.Add(-time.Nanosecond), to)
	if err != nil {
		return Result{}, err
	}
	var ribTimes, updTimes []time.Time
	for _, f := range listed {
		if f.Kind == KindRIB {
			ribTimes = append(ribTimes, f.Start)
		} else {
			updTimes = append(updTimes, f.Start)
		}
	}
	initDump, _, err := reduce.Window(from, to, ribTimes, updTimes)
	if err != nil {
		return Result{}, fmt.Errorf("ingest: full: %w", err)
	}
	var files []FileRef
	for _, f := range listed {
		if !f.Start.Before(initDump) {
			files = append(files, f)
		}
	}
	// files[0] is the dump at initDump: a dump sorts before updates of its time.

	r := &run{cfg: &cfg}
	in := reduce.NewInterner()
	red, err := reduce.New(cfg.Peers, in, r.collect)
	if err != nil {
		return Result{}, fmt.Errorf("ingest: full: %w", err)
	}
	r.red = red
	if err := r.apply(ctx, src, files, true); err != nil {
		return Result{}, err
	}
	state := r.finish(files)

	base := initDump.Unix()
	// The window ends at to. Changes stamped at or after it (records of the
	// last files that run past to) wait in the state for the next generation.
	end := to.Unix()
	var now []reduce.Change
	now, state.Pending = splitAt(r.changes, end)
	gaps := r.gaps(initDump, to, nil)
	ix, err := index.Build(base, end, now, state.Sets, gaps)
	if err != nil {
		return Result{}, fmt.Errorf("ingest: full: %w", err)
	}
	if cutoff := max(base, to.Add(-cfg.window()).Unix()); cutoff > base {
		if ix, err = index.Merge(ix, nil, state.Sets, nil, cutoff, end); err != nil {
			return Result{}, fmt.Errorf("ingest: full: %w", err)
		}
	}
	ix.Gen = prev.Current.Gen + 1
	res, err := publish(ctx, &cfg, st, ix, state, r, prev, objGen)
	res.Duration, res.Files = time.Since(began), len(files)
	if err != nil || res.LostRace {
		return res, err
	}
	res.Deleted = collectGarbage(ctx, &cfg, st, res.Gen)
	return res, nil
}

// Incremental adds the input files after the manifest's cursor, up to upTo,
// to the current generation N-1 (blueprint §6 step 2): it loads segment N-1
// and state N-1 (checksums verified), restores the reducer, applies the files
// (resyncing at table dumps), merges with the cutoff upTo - WindowDays, writes
// segment N and state N under new names and commits the manifest at the
// object generation it read. A lost race returns LostRace and no error, and
// publishes nothing. After a commit, the generations the manifest no longer
// names (older than N-2) are deleted.
func Incremental(ctx context.Context, cfg Config, src Source, st store.Store, upTo time.Time) (Result, error) {
	began := time.Now()
	if err := checkConfig(cfg); err != nil {
		return Result{}, err
	}
	name := manifest.Name(cfg.Env)
	m, objGen, err := manifest.Read(ctx, st, name)
	if err != nil {
		return Result{}, fmt.Errorf("ingest: incremental: %w", err)
	}
	if objGen == 0 {
		return Result{}, fmt.Errorf("ingest: incremental: no manifest at %s: run a full build first", name)
	}
	cur := m.Current
	old, err := loadSegment(ctx, st, cur)
	if err != nil {
		return Result{}, err
	}
	saved, err := loadState(ctx, st, cur)
	if err != nil {
		return Result{}, err
	}
	if saved.CursorFile != m.InputCursor.File {
		return Result{}, fmt.Errorf("ingest: incremental: state cursor %q, manifest cursor %q", saved.CursorFile, m.InputCursor.File)
	}

	if cfg.MaxSpan > 0 {
		if limit := time.Unix(old.End, 0).Add(cfg.MaxSpan).UTC(); upTo.After(limit) {
			cfg.log().Info("catching up: window advance capped", "upto", upTo.UTC().Format(time.RFC3339),
				"capped_to", limit.Format(time.RFC3339), "max_span", cfg.MaxSpan.String())
			upTo = limit
		}
	}
	if upTo.Unix() <= old.End {
		return Result{Gen: cur.Gen}, fmt.Errorf("ingest: incremental: -upto %s, window ends %s: %w",
			upTo.UTC().Format(time.RFC3339), time.Unix(old.End, 0).UTC().Format(time.RFC3339), ErrUpToDate)
	}

	r := &run{cfg: &cfg}
	red, _, err := reduce.Restore(saved, r.collect)
	if err != nil {
		return Result{}, fmt.Errorf("ingest: incremental: restore state %s: %w", cur.State, err)
	}
	r.red = red
	files, err := src.Files(ctx, m.InputCursor.Time, upTo)
	if err != nil {
		return Result{}, err
	}
	if err := r.apply(ctx, src, files, false); err != nil {
		return Result{}, err
	}
	state := r.finish(files)
	if len(files) == 0 {
		state.CursorFile = saved.CursorFile
	}

	cutoff := max(old.Base, upTo.Add(-cfg.window()).Unix())
	end := upTo.Unix()
	// The previous run's pending Changes come first: they were emitted before
	// anything this run applied.
	var now []reduce.Change
	now, state.Pending = splitAt(append(saved.Pending, r.changes...), end)
	// Update files of the previous run that reach past its end cover the
	// start of this run's span.
	before, err := src.Files(ctx, time.Unix(old.End, 0).Add(-cfg.updateEvery()), time.Unix(old.End, 0))
	if err != nil {
		return Result{}, err
	}
	gaps := r.gaps(time.Unix(old.End, 0), upTo, before)
	ix, err := index.Merge(old, now, state.Sets, gaps, cutoff, end)
	if err != nil {
		return Result{}, fmt.Errorf("ingest: incremental: %w", err)
	}
	ix.Gen = cur.Gen + 1
	if len(files) == 0 {
		r.cursor = m.InputCursor
	}
	res, err := publish(ctx, &cfg, st, ix, state, r, m, objGen)
	res.Duration, res.Files = time.Since(began), len(files)
	if err != nil || res.LostRace {
		return res, err
	}

	res.Deleted = collectGarbage(ctx, &cfg, st, res.Gen)
	return res, nil
}

// collectGarbage runs after generation gen was committed. It deletes every
// segment and state object of this environment whose generation is at most
// gen and that the manifest does not name: generations older than N-2, and
// orphans of runs that crashed or lost the race before their commit (F1).
// Objects of later generations are left alone: a run that read this manifest
// may be writing them. Failures are logged, not returned: the generation is
// published, and the next run tries again.
func collectGarbage(ctx context.Context, cfg *Config, st store.Store, gen uint64) []string {
	m, _, err := manifest.Read(ctx, st, manifest.Name(cfg.Env))
	if err != nil || m.Current.Gen < gen {
		cfg.log().Warn("garbage collection skipped", "gen", gen, "err", err)
		return nil
	}
	named := map[string]bool{m.Current.Segment: true, m.Current.State: true}
	for _, p := range m.Previous {
		named[p.Segment], named[p.State] = true, true
	}
	var deleted []string
	for _, prefix := range []string{"segments/" + cfg.Env + "/", "state/" + cfg.Env + "/"} {
		names, err := st.List(ctx, prefix)
		if err != nil {
			cfg.log().Warn("garbage collection: list", "prefix", prefix, "err", err)
			continue
		}
		for _, name := range names {
			g, ok := objectGen(name)
			if !ok || named[name] || g > gen {
				continue
			}
			if err := st.Delete(ctx, name); err != nil && !errors.Is(err, store.ErrNotFound) {
				cfg.log().Warn("garbage collection: delete", "object", name, "err", err)
				continue
			}
			deleted = append(deleted, name)
		}
	}
	if len(deleted) > 0 {
		cfg.log().Info("garbage collected", "gen", gen, "objects", deleted)
	}
	return deleted
}

// objectGen parses the generation out of a name made by manifest.SegmentName
// or manifest.StateName; other names (such as a hand-uploaded sample) are not
// generations, and ok is false.
func objectGen(name string) (gen uint64, ok bool) {
	base := path.Base(name)
	rest, found := strings.CutPrefix(base, "gen-")
	if !found {
		if rest, found = strings.CutPrefix(base, "state-gen-"); !found {
			return 0, false
		}
	}
	digits, _, found := strings.Cut(rest, "-")
	if !found || len(digits) != 8 {
		return 0, false
	}
	g, err := strconv.ParseUint(digits, 10, 64)
	return g, err == nil && g > 0
}

func checkConfig(cfg Config) error {
	switch {
	case cfg.Env == "":
		return errors.New("ingest: no environment")
	case cfg.WindowDays <= 0:
		return fmt.Errorf("ingest: window of %d days", cfg.WindowDays)
	case len(cfg.Peers) == 0:
		return errors.New("ingest: no peers")
	}
	return nil
}

// run is one ingest run's reducer and what it collected.
type run struct {
	cfg     *Config
	red     *reduce.Reducer
	peers   []mrt.PeerKey // Record.Peer indexes these
	pipe    Stats
	changes []reduce.Change
	updates int64
	errs    int // Result.DecodeErrors
	cursor  manifest.Cursor
	updated []time.Time // starts of the update files applied
	bad     []time.Time // starts of those with records that failed to decode
}

// gaps returns the run's coverage gaps over [from, to), counting the update
// files of extra as covering too, and logs them.
func (r *run) gaps(from, to time.Time, extra []FileRef) []index.Interval {
	starts := slices.Clone(r.updated)
	for _, f := range extra {
		if f.Kind == KindUpdates {
			starts = append(starts, f.Start)
		}
	}
	gaps := CoverageGaps(starts, r.bad, r.cfg.updateEvery(), from, to)
	for _, g := range gaps {
		r.cfg.log().Warn("coverage gap",
			"from", time.Unix(int64(g.Start), 0).UTC().Format(time.RFC3339),
			"to", time.Unix(int64(g.End), 0).UTC().Format(time.RFC3339))
	}
	return gaps
}

func (r *run) collect(c reduce.Change) { r.changes = append(r.changes, c) }

// apply feeds files to the reducer in order, one at a time. A table dump
// initialises the reducer when init is set and it is the first file, and
// resyncs it otherwise; a dump that does not decode completely is skipped
// (logged), as applying part of it would withdraw what is missing. The second
// is sealed at every file boundary, so where a run stops does not change the
// Changes (incremental equals full).
//
// Update files are opened and decoded concurrently by Run (R18) and reach the
// reducer strictly in file order on this goroutine, so the reducer sees
// exactly the record stream RunSequential (Config.Sequential) gives it. Table
// dumps come through in their place unopened, and are streamed from src into
// the reducer here, entry by entry, never held whole in memory.
func (r *run) apply(ctx context.Context, src Source, files []FileRef, init bool) error {
	pc := r.cfg.Pipeline
	pc.Peers = r.cfg.Peers
	r.peers = pc.Peers
	runner := Run
	if r.cfg.Sequential {
		runner = RunSequential
	}
	st, err := runner(ctx, src, files, pc, func(b *Batch) error {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("ingest: %w", err)
		}
		var err error
		if b.Deferred {
			err = r.dump(ctx, src, b.File, init && b.Index == 0)
		} else {
			err = r.updateFile(ctx, b)
		}
		if err != nil {
			return err
		}
		r.red.Seal()
		return nil
	})
	r.pipe = st
	r.cfg.log().Info("decode pipeline", "files", st.Files, "records", st.Records,
		"dumps", st.Dumps, "downloaders", st.Downloaders, "decoders", st.Decoders, "wall", st.Wall,
		"open_busy", st.OpenBusy, "decode_busy", st.DecodeBusy, "reduce_busy", st.ConsumeBusy,
		"admit_wait", st.AdmitWait, "max_reorder", st.MaxReorder)
	return err
}

// dump initialises or resyncs the reducer from table dump f, streamed: each
// entry goes to the reducer as it is decoded, so a dump (about 18M entries
// for 17 peers) is never held whole.
//
// A resync dump that cannot be downloaded fails the run before anything is
// published, so the next run tries it again. One missing upstream (404) is
// skipped, so that a dump never published blocks nothing; so is one that
// downloads and does not decode.
func (r *run) dump(ctx context.Context, src Source, f FileRef, isInit bool) error {
	t := uint32(f.Start.Unix()) //nolint:gosec // MRT time range
	var download error          // why the file could not be fetched whole
	dump := func(yield func(mrt.RIBEntry) error) error {
		rc, err := src.Open(ctx, f)
		if err != nil {
			if !errors.Is(err, fetch.ErrMissing) {
				download = err
			}
			return err
		}
		defer func() { _ = rc.Close() }() // read-only
		s, err := mrt.ReadRIB(ctx, rc, yield)
		if d, ok := rc.(interface{ DownloadErr() error }); ok && d.DownloadErr() != nil {
			download = d.DownloadErr()
			return download
		}
		switch {
		case err != nil:
			return err
		case s.Errors > 0:
			return fmt.Errorf("%d records failed to decode", s.Errors)
		case s.RIBEntries == 0:
			return errors.New("no RIB entries")
		}
		return nil
	}
	if isInit {
		if err := r.red.InitFromRIB(t, dump); err != nil {
			return fmt.Errorf("ingest: init dump %s: %w", f.Name, err)
		}
		return nil
	}
	drift, err := r.red.Resync(t, dump)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("ingest: %w", ctx.Err())
		}
		if download != nil {
			return fmt.Errorf("ingest: dump %s: %w", f.Name, download)
		}
		r.cfg.log().Warn("dump skipped", "file", f.Name, "err", err)
		return nil
	}
	r.cfg.log().Info("resync", "dump", f.Name, "agreement", drift.Agreement())
	return nil
}

func (r *run) updateFile(ctx context.Context, b *Batch) error {
	f := b.File
	if !b.Opened {
		// Not opened. A file missing upstream (404) is a coverage gap: it
		// never joins r.updated. Any other open error fails the run.
		if errors.Is(b.Err, fetch.ErrMissing) {
			r.cfg.log().Warn("update file missing upstream", "file", f.Name)
			return nil
		}
		if ctx.Err() != nil {
			return fmt.Errorf("ingest: %w", ctx.Err())
		}
		return b.Err
	}
	if b.Retried != nil {
		r.cfg.log().Warn("damaged update file downloaded again", "file", f.Name,
			"first_err", b.Retried, "still_damaged", b.Err != nil)
	}
	r.updated = append(r.updated, f.Start)
	for i := range b.Records {
		rec := &b.Records[i]
		if rec.Kind() == RecState {
			r.red.ApplyState(rec.State(r.peers))
		} else {
			r.updates++
			r.red.ApplyUpdate(rec.Update(r.peers))
		}
	}
	err := b.Err
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("ingest: %w", ctx.Err())
	case corrupt(err):
		// b.Records is empty: the file's whole span is a gap.
		r.cfg.log().Warn("corrupt update file: its records are dropped", "file", f.Name, "err", err)
		r.bad = append(r.bad, f.Start)
		r.errs++
	case errors.Is(err, mrt.ErrTruncated):
		r.cfg.log().Warn("truncated update file", "file", f.Name, "err", err)
		r.bad = append(r.bad, f.Start)
		r.errs++
	case err != nil:
		return fmt.Errorf("ingest: %s: %w", f.Name, err)
	}
	r.errs += b.Stats.Errors
	if b.Stats.Errors > 0 {
		r.cfg.log().Warn("update records failed to decode", "file", f.Name, "errors", b.Stats.Errors)
		if !slices.Contains(r.bad, f.Start) {
			r.bad = append(r.bad, f.Start)
		}
	}
	return nil
}

// finish snapshots the reducer (sealing the last second) and records the
// cursor: the last file applied.
func (r *run) finish(files []FileRef) *reduce.State {
	state := r.red.Snapshot()
	if len(files) > 0 {
		last := files[len(files)-1]
		state.CursorFile = last.Name
		r.cursor = manifest.Cursor{File: last.Name, Time: last.Start.UTC()}
	}
	return state
}

// publish writes the segment and the state of ix under unique names, then
// commits the manifest naming them at object generation objGen. A rerun that
// finds its objects already there (a crash after they were written) checks
// that they hold the same bytes and goes on: rebuilds are deterministic, so
// they do.
func publish(ctx context.Context, cfg *Config, st store.Store, ix *index.Index, state *reduce.State, r *run, prev manifest.Manifest, objGen int64) (Result, error) {
	res := Result{Gen: ix.Gen, ChangesIndexed: int64(len(ix.Ev)), UpdatesProcessed: r.updates, DecodeErrors: r.errs,
		UpTo: time.Unix(ix.End, 0).UTC()}
	if err := checkEnd(ix, state.Pending); err != nil {
		return res, err
	}

	var code [20]byte
	if b, err := hex.DecodeString(cfg.CodeVersion); err == nil && len(b) == len(code) {
		copy(code[:], b)
	}
	var seg bytes.Buffer
	segSum, _, err := segment.Write(&seg, ix, segment.Meta{Gen: ix.Gen, CodeVersion: code})
	if err != nil {
		return res, fmt.Errorf("ingest: write segment: %w", err)
	}
	var stb bytes.Buffer
	stSum, _, err := segment.WriteState(&stb, state, ix.Gen)
	if err != nil {
		return res, fmt.Errorf("ingest: write state: %w", err)
	}
	res.Segment = manifest.SegmentName(cfg.Env, ix.Gen, segSum)
	res.State = manifest.StateName(cfg.Env, ix.Gen, stSum)
	for _, o := range []struct {
		name string
		b    []byte
	}{{res.Segment, seg.Bytes()}, {res.State, stb.Bytes()}} {
		if err := createOnce(ctx, cfg.log(), st, o.name, o.b); err != nil {
			return res, err
		}
		res.BytesWritten += int64(len(o.b))
	}
	if cfg.FailAt == FailAfterSegmentUpload {
		cfg.log().Error("F1 hook: panicking before commit", "gen", ix.Gen, "segment", res.Segment, "state", res.State)
		panic("ingest: F1 hook: " + FailAfterSegmentUpload)
	}

	now := cfg.now()
	ref := manifest.GenRef{
		Gen:              ix.Gen,
		Segment:          res.Segment,
		SegmentCRC:       crc32.Checksum(seg.Bytes(), castagnoli),
		State:            res.State,
		StateCRC:         crc32.Checksum(stb.Bytes(), castagnoli),
		SHA256:           hex.EncodeToString(segSum[:]),
		ChangesIndexed:   res.ChangesIndexed,
		UpdatesProcessed: res.UpdatesProcessed,
		CreatedAt:        now,
	}
	m := manifest.Manifest{
		Schema:      manifest.Schema,
		Collector:   cfg.Collector,
		WindowDays:  cfg.WindowDays,
		Current:     ref,
		InputCursor: r.cursor,
		GapsTotal:   len(ix.Gaps),
		UpdatedAt:   now,
		CodeVersion: cfg.CodeVersion,
	}
	for _, p := range cfg.Peers {
		m.Peers = append(m.Peers, fmt.Sprintf("%s AS%d", p.Addr, p.ASN))
	}
	if prev.Current.Gen != 0 {
		m.Previous = append([]manifest.GenRef{prev.Current}, prev.Previous...)
		m.Previous = m.Previous[:min(len(m.Previous), manifest.MaxPrevious)]
	}
	mb, err := manifest.Encode(m)
	if err != nil {
		return res, err
	}
	err = manifest.Commit(ctx, st, manifest.Name(cfg.Env), m, objGen)
	switch {
	case errors.Is(err, store.ErrPrecondition):
		cfg.log().Info("lost manifest race, exiting cleanly", "gen", ix.Gen, "expected_object_generation", objGen)
		res.LostRace = true
		return res, nil
	case err != nil:
		return res, fmt.Errorf("ingest: %w", err)
	}
	res.BytesWritten += int64(len(mb))
	return res, nil
}

// splitAt splits changes, in emission order, into those stamped before end
// and those at or after it, each keeping its order.
func splitAt(changes []reduce.Change, end int64) (before, after []reduce.Change) {
	for _, c := range changes {
		if int64(c.T) < end {
			before = append(before, c)
		} else {
			after = append(after, c)
		}
	}
	return before, after
}

// checkEnd asserts the window invariant: no event of ix is stamped at or after
// its End, and every pending Change is (so it belongs to a later generation).
func checkEnd(ix *index.Index, pending []reduce.Change) error {
	for _, e := range ix.Ev {
		if ix.Base+int64(e.T) >= ix.End {
			return fmt.Errorf("ingest: event at %d, at or after the window's end %d", ix.Base+int64(e.T), ix.End)
		}
	}
	for _, c := range pending {
		if int64(c.T) < ix.End {
			return fmt.Errorf("ingest: pending change of %v at %d, before the window's end %d", c.Prefix, c.T, ix.End)
		}
	}
	return nil
}

// createOnce creates name with b. An object already there (a rerun after a
// crash, or a concurrent run over the same input) counts as success when its
// size and CRC-32C are b's and so are its bytes. Names carry a hash of the
// content, so other bytes under one name should be impossible: it is an error.
func createOnce(ctx context.Context, log *slog.Logger, st store.Store, name string, b []byte) error {
	_, err := st.Create(ctx, name, bytes.NewReader(b))
	if !errors.Is(err, store.ErrExists) {
		if err != nil {
			return fmt.Errorf("ingest: %w", err)
		}
		return nil
	}
	have, attrs, err := st.Read(ctx, name)
	if err != nil {
		return fmt.Errorf("ingest: %s exists: %w", name, err)
	}
	want, got := crc32.Checksum(b, castagnoli), crc32.Checksum(have, castagnoli)
	if attrs.Size != int64(len(b)) || got != want || !bytes.Equal(have, b) {
		return fmt.Errorf("ingest: %s exists with other bytes: %d bytes, crc32c %08x, want %d bytes, crc32c %08x",
			name, attrs.Size, got, len(b), want)
	}
	log.Info("object already exists with the same bytes", "object", name, "bytes", attrs.Size, "crc32c", got)
	return nil
}

// loadSegment loads ref's segment after checking the whole object's CRC-32C
// and SHA-256 against the manifest.
func loadSegment(ctx context.Context, st store.Store, ref manifest.GenRef) (*index.Index, error) {
	ra, size, err := openVerified(ctx, st, ref.Segment, ref.SegmentCRC, ref.SHA256)
	if err != nil {
		return nil, err
	}
	defer func() { _ = ra.Close() }() // read-only
	ix, _, err := segment.Load(ctx, ra, size)
	if err != nil {
		return nil, fmt.Errorf("ingest: load %s: %w", ref.Segment, err)
	}
	return ix, nil
}

// loadState loads ref's reducer state after checking its CRC-32C. A missing
// or corrupt state fails the run (blueprint §6 step 4).
func loadState(ctx context.Context, st store.Store, ref manifest.GenRef) (*reduce.State, error) {
	ra, size, err := openVerified(ctx, st, ref.State, ref.StateCRC, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = ra.Close() }() // read-only
	s, err := segment.LoadState(ctx, ra, size)
	if err != nil {
		return nil, fmt.Errorf("ingest: load %s: %w", ref.State, err)
	}
	return s, nil
}

// openVerified streams the object once through CRC-32C (and SHA-256 unless
// wantSHA is empty) and returns it open for the section loader.
func openVerified(ctx context.Context, st store.Store, name string, wantCRC uint32, wantSHA string) (store.ReaderAtCloser, int64, error) {
	ra, attrs, err := st.ReaderAt(ctx, name)
	if err != nil {
		return nil, 0, fmt.Errorf("ingest: open %s: %w", name, err)
	}
	c := crc32.New(castagnoli)
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(c, h), io.NewSectionReader(ra, 0, attrs.Size)); err != nil {
		_ = ra.Close()
		return nil, 0, fmt.Errorf("ingest: read %s: %w", name, err)
	}
	if got := c.Sum32(); got != wantCRC {
		_ = ra.Close()
		return nil, 0, fmt.Errorf("ingest: %s: crc32c %08x, manifest says %08x", name, got, wantCRC)
	}
	if got := hex.EncodeToString(h.Sum(nil)); wantSHA != "" && got != wantSHA {
		_ = ra.Close()
		return nil, 0, fmt.Errorf("ingest: %s: sha256 %s, manifest says %s", name, got, wantSHA)
	}
	return ra, attrs.Size, nil
}
