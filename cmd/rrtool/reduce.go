package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strings"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/ingest"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

type reduceOpts struct {
	root, collector, day, peersPath, out string
	initRIB, resync                      bool
	memprofile                           string
	// betweenFiles aligns dumps as ingest does (docs/design.md, "In ingest
	// runs (Phase 11)"): a dump is applied between files, after every update
	// file that starts before it (spilled records included), and the second
	// is sealed after every file and dump. Unset, a dump is applied inside
	// the record stream, before the first record stamped at or after its
	// time, and nothing is sealed (rules 1-4 alone; the day-2 evidence).
	betweenFiles bool
	// dumpTap, unless nil, wraps every dump the reducer reads, so a caller
	// sees the same entries (benchprep's B3 snapshots).
	dumpTap func(f fileRef, d reduce.Dump) reduce.Dump
	// updates, unless nil, reads an update file instead of streamUpdates, with
	// the same records in the same order (prefetch.go decodes them ahead).
	updates func(ctx context.Context, f fileRef, peerSet map[mrt.PeerKey]bool, onUpdate func(mrt.Update) error, onState func(mrt.StateChange) error) (mrt.Stats, error)
	// onDisagree, unless nil, gets every (peer, prefix) pair that differs at
	// the dump stamped t, before the state is resynced to it.
	onDisagree func(t uint32, d reduce.Disagreement)
	// endDump also compares with the table dump stamped at the window's end.
	endDump bool
}

func parseReduceFlags(args []string) (reduceOpts, error) {
	var o reduceOpts
	fs := flag.NewFlagSet("reduce", flag.ContinueOnError)
	fs.StringVar(&o.root, "root", "data/raw", "raw data root")
	fs.StringVar(&o.collector, "collector", "route-views2", "RouteViews collector")
	fs.StringVar(&o.day, "day", "", "day to reduce, YYYY-MM-DD (UTC; required)")
	fs.StringVar(&o.peersPath, "peers", "data/peers.json", "path to peers JSON file")
	fs.StringVar(&o.out, "out", "results", "results directory")
	fs.BoolVar(&o.initRIB, "init-rib", true, "initialise from the first RIB at or after the day's start (alignment rule)")
	fs.BoolVar(&o.resync, "resync-every-dump", true, "compare with and resync to every later RIB of the day")
	fs.StringVar(&o.memprofile, "memprofile", "", "write a heap profile to this file at the end of the input")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("reduce: unexpected arguments: %v", fs.Args())
	}
	if o.day == "" {
		return o, errors.New("reduce: -day is required")
	}
	return o, nil
}

func loadPeers(path string) ([]mrt.PeerKey, error) {
	b, err := os.ReadFile(path) //nolint:gosec // operator-supplied peers config path
	if err != nil {
		return nil, fmt.Errorf("reduce: read peers: %w", err)
	}
	var pj []peerJSON
	if err := json.Unmarshal(b, &pj); err != nil {
		return nil, fmt.Errorf("reduce: parse peers: %w", err)
	}
	peers := make([]mrt.PeerKey, 0, len(pj))
	for _, p := range pj {
		addr, err := netip.ParseAddr(p.Addr)
		if err != nil {
			return nil, fmt.Errorf("reduce: invalid peer addr %q: %w", p.Addr, err)
		}
		peers = append(peers, mrt.PeerKey{Addr: addr, ASN: p.ASN})
	}
	return peers, nil
}

// streamUpdates decodes one update file, handing the listed peers' records to
// the callbacks in file order as they are decoded.
func streamUpdates(ctx context.Context, path string, peerSet map[mrt.PeerKey]bool, onUpdate func(mrt.Update) error, onState func(mrt.StateChange) error) (mrt.Stats, error) {
	rc, err := mrt.Open(path)
	if err != nil {
		return mrt.Stats{}, err
	}
	defer func() { _ = rc.Close() }() // read-only
	return mrt.ReadUpdates(ctx, rc,
		func(u mrt.Update) error {
			if !peerSet[u.Peer] {
				return nil
			}
			return onUpdate(u)
		},
		func(s mrt.StateChange) error {
			if !peerSet[s.Peer] {
				return nil
			}
			return onState(s)
		},
	)
}

// reduceResult is what one run measured; it is also the raw JSON evidence.
type reduceResult struct {
	Where      string
	CPU        string
	GOMAXPROCS int
	GoVersion  string
	Collector  string
	Day        string
	Peers      int
	InitRIB    bool
	Resync     bool

	start, end       time.Time        // the window [start, end) after alignment
	gaps             []index.Interval // coverage gaps, Unix seconds (ingest.CoverageGaps)
	From, To         string           // the same
	InitDump         string           `json:",omitempty"`
	UpdateFiles      int
	UpdateFilesDay   int // update files a full day has
	MissingFiles     []string
	FileErrors       []string
	UpdatesDecoded   int // announcements + withdrawals of all peers in the files
	UpdatesProcessed int // announcements + withdrawals of the listed peers inside the window
	DroppedBefore    int // listed peers' records stamped before the window
	DroppedAfter     int // listed peers' records stamped at or after its end
	LateRecords      int // records stamped before the record preceding them
	SessionResets    int

	Baseline        int // Changes stamped at the init dump
	Changes         int // Changes after the baseline
	ResyncChanges   int // of those, Changes stamped at a resync dump's second
	ToEmpty         int // of those, Changes to the empty set (the prefix disappears)
	FromEmpty       int // of those, Changes from the empty set (it appears or returns)
	TopChanges      int // of those, Changes of the Top prefixes
	Prefixes        int
	Announced       int // prefixes announced at the end
	InternedSets    int
	ChangesPerDay   int64
	E28             int64
	E28WithoutTop   int64 // the projection without the Top prefixes
	E28WithBaseline int64
	Dumps           []dumpDrift
	Total           driftCounts
	SkippedDumps    []string
	Top             []prefixChanges
}

type driftCounts struct {
	Equal, OnlyState, OnlyDump, Differ int
	Agreement                          float64
}

type peerDriftJSON struct {
	Addr string
	ASN  uint32
	driftCounts
}

type dumpDrift struct {
	File string
	T    string
	driftCounts
	PerPeer []peerDriftJSON
}

type prefixChanges struct {
	Prefix  string
	Changes int
}

// ribDump streams a dump file to the reducer. A dump that does not decode
// completely is an error: applying part of it would withdraw what is missing.
func ribDump(ctx context.Context, path string) reduce.Dump {
	return func(yield func(mrt.RIBEntry) error) error {
		rc, err := mrt.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }() // read-only
		st, err := mrt.ReadRIB(ctx, rc, yield)
		switch {
		case err != nil:
			return err
		case st.Errors > 0:
			return fmt.Errorf("%d records failed to decode", st.Errors)
		case st.RIBEntries == 0:
			return errors.New("no RIB entries")
		}
		return nil
	}
}

func runReduce(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	o, err := parseReduceFlags(args)
	if err != nil {
		return err
	}
	day, err := time.Parse("2006-01-02", o.day)
	if err != nil {
		return fmt.Errorf("reduce: -day: %w", err)
	}
	peers, err := loadPeers(o.peersPath)
	if err != nil {
		return err
	}
	res, _, err := reduceDay(ctx, o, day.UTC(), peers, nil, log)
	if err != nil {
		return err
	}
	if err := printReduce(stdout, res); err != nil {
		return fmt.Errorf("reduce: %w", err)
	}
	if !o.initRIB || !o.resync {
		return nil // not a measurement of E: leave the report alone
	}
	section := renderPhase3(res)
	if _, err := fmt.Fprintf(stdout, "\n%s", section); err != nil {
		return fmt.Errorf("reduce: %w", err)
	}
	return writePhase3(o.out, res, section)
}

// writeHeapProfile writes the allocation profile with up-to-date live bytes.
func writeHeapProfile(path string) error {
	f, err := os.Create(path) //nolint:gosec // operator-supplied profile path
	if err != nil {
		return fmt.Errorf("reduce: memprofile: %w", err)
	}
	runtime.GC()
	if err := errors.Join(pprof.WriteHeapProfile(f), f.Close()); err != nil {
		return fmt.Errorf("reduce: memprofile: %w", err)
	}
	return nil
}

// fileTimes returns the files by start time, and the start times.
func fileTimes(files []fileRef) (map[time.Time]fileRef, []time.Time) {
	byTime := make(map[time.Time]fileRef, len(files))
	times := make([]time.Time, 0, len(files))
	for _, f := range files {
		byTime[f.T] = f
		times = append(times, f.T)
	}
	return byTime, times
}

// reduceDay is reduceWindow for one day.
func reduceDay(ctx context.Context, o reduceOpts, day time.Time, peers []mrt.PeerKey, onChange func(reduce.Change), log *slog.Logger) (*reduceResult, *reduce.Interner, error) {
	return reduceWindow(ctx, o, day, day.Add(24*time.Hour), peers, onChange, log)
}

// ceilTime rounds t up to a multiple of step, which must divide a day.
func ceilTime(t time.Time, step time.Duration) time.Time {
	if r := t.Truncate(step); !r.Equal(t) {
		return r.Add(step)
	}
	return t
}

// listRIBs lists the table dumps of [from, end), and the one stamped at end
// when o.endDump is set.
func listRIBs(o reduceOpts, from, end time.Time) (present []fileRef, missing []string) {
	if o.endDump {
		end = end.Add(time.Second)
	}
	return listFiles(o.root, o.collector, "rib", "RIBS", ceilTime(from, 2*time.Hour), end, 2*time.Hour)
}

// reduceWindow reduces [from, end), both in UTC. onChange, unless it is nil,
// gets every Change in the order the reducer emits them, the baseline included;
// their Set values are ids of the returned Interner.
func reduceWindow(ctx context.Context, o reduceOpts, from, end time.Time, peers []mrt.PeerKey, onChange func(reduce.Change), log *slog.Logger) (*reduceResult, *reduce.Interner, error) {
	peerSet := make(map[mrt.PeerKey]bool, len(peers))
	for _, p := range peers {
		peerSet[p] = true
	}
	updFiles, updMissing := listFiles(o.root, o.collector, "updates", "UPDATES", ceilTime(from, 15*time.Minute), end, 15*time.Minute)
	if len(updFiles) == 0 {
		return nil, nil, fmt.Errorf("reduce: no update files found for %s from %s to %s under %s",
			o.collector, from.Format(time.RFC3339), end.Format(time.RFC3339), o.root)
	}
	ribFiles, ribMissing := listRIBs(o, from, end)

	res := &reduceResult{
		Where: "local", CPU: cpuModel(), GOMAXPROCS: runtime.GOMAXPROCS(0), GoVersion: runtime.Version(),
		Collector: o.collector, Day: o.day, Peers: len(peers), InitRIB: o.initRIB, Resync: o.resync,
		UpdateFilesDay: updatesPerDay, MissingFiles: updMissing,
	}

	// The window: [start, end), and the dumps to read inside it.
	start := from
	if o.initRIB {
		ribByTime, ribTimes := fileTimes(ribFiles)
		updByTime, updTimes := fileTimes(updFiles)
		initDump, times, err := reduce.Window(from, end, ribTimes, updTimes)
		if err != nil {
			return nil, nil, err
		}
		start = initDump
		updFiles = updFiles[:0:0]
		for _, t := range times {
			updFiles = append(updFiles, updByTime[t])
		}
		res.InitDump = ribByTime[initDump].Name
	}
	var dumps []fileRef
	for _, f := range ribFiles {
		if (o.initRIB && f.T.Equal(start)) || (o.resync && f.T.After(start)) {
			dumps = append(dumps, f)
		}
	}
	if o.initRIB || o.resync {
		res.MissingFiles = append(res.MissingFiles, ribMissing...)
	}
	if len(res.MissingFiles) > 0 {
		log.Warn("missing files", "count", len(res.MissingFiles))
	}
	res.start, res.end = start, end
	res.From, res.To, res.UpdateFiles = start.Format(time.RFC3339), end.Format(time.RFC3339), len(updFiles)

	in := reduce.NewInterner()
	counts := make(map[netip.Prefix]int)
	dumpSec := make(map[uint32]bool)
	red, err := reduce.New(peers, in, func(c reduce.Change) {
		if onChange != nil {
			onChange(c)
		}
		if o.initRIB && int64(c.T) == start.Unix() {
			res.Baseline++
			return
		}
		res.Changes++
		if c.Set == 0 {
			res.ToEmpty++
		}
		if dumpSec[c.T] {
			res.ResyncChanges++
		}
		counts[c.Prefix]++
	})
	if err != nil {
		return nil, nil, err
	}

	// nextDump streams the next dump into the reducer: the first one
	// initialises the state when -init-rib is set, the others resync it. A
	// dump that fails leaves the state alone.
	next := 0
	nextDump := func() error {
		f := dumps[next]
		isInit := o.initRIB && next == 0
		next++
		t := uint32(f.T.Unix()) //nolint:gosec // MRT time range
		dump := ribDump(ctx, f.path)
		if o.dumpTap != nil {
			dump = o.dumpTap(f, dump)
		}
		if isInit {
			if err := red.InitFromRIB(t, dump); err != nil {
				return fmt.Errorf("init dump %s: %w", f.Name, err)
			}
			log.Info("initialised", "dump", f.Name, "prefixes", red.Len())
			return nil
		}
		dumpSec[t] = true
		var each func(reduce.Disagreement)
		if o.onDisagree != nil {
			each = func(d reduce.Disagreement) { o.onDisagree(t, d) }
		}
		drift, err := red.ResyncEach(t, dump, each)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			delete(dumpSec, t)
			log.Warn("dump skipped", "file", f.Name, "err", err)
			res.SkippedDumps = append(res.SkippedDumps, fmt.Sprintf("%s: %v", f.Name, err))
			return nil
		}
		res.addDrift(f, drift)
		log.Info("resync", "dump", f.Name, "agreement", drift.Agreement())
		return nil
	}

	// admit applies the window to a listed peer's record stamped t, and the
	// dumps that precede it.
	var prevT uint32
	var dumpErr error // a dump's fatal error, not to be taken for the update file's
	admit := func(t uint32) (bool, error) {
		if o.initRIB && !reduce.InWindow(t, start, end) {
			if int64(t) < start.Unix() {
				res.DroppedBefore++
			} else {
				res.DroppedAfter++
			}
			return false, nil
		}
		for !o.betweenFiles && next < len(dumps) && dumps[next].T.Unix() <= int64(t) {
			if dumpErr = nextDump(); dumpErr != nil {
				return false, dumpErr
			}
		}
		if t < prevT {
			res.LateRecords++
		}
		prevT = t
		return true, nil
	}
	onUpdate := func(u mrt.Update) error {
		ok, err := admit(u.T)
		if !ok {
			return err
		}
		res.UpdatesProcessed++
		red.ApplyUpdate(u)
		return nil
	}
	onState := func(s mrt.StateChange) error {
		ok, err := admit(s.T)
		if !ok {
			return err
		}
		if s.Old == mrt.StateEstablished && s.New != mrt.StateEstablished {
			res.SessionResets++
		}
		red.ApplyState(s)
		return nil
	}

	// One file at a time, in order, each record reduced as it is decoded: no
	// file is ever held decoded.
	var updStarts, bad []time.Time
	for _, f := range updFiles {
		for o.betweenFiles && next < len(dumps) && !dumps[next].T.After(f.T) {
			if err := nextDump(); err != nil {
				return nil, nil, fmt.Errorf("reduce: %w", err)
			}
			red.Seal()
		}
		updStarts = append(updStarts, f.T)
		var st mrt.Stats
		var err error
		if o.updates != nil {
			st, err = o.updates(ctx, f, peerSet, onUpdate, onState)
		} else {
			st, err = streamUpdates(ctx, f.path, peerSet, onUpdate, onState)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, fmt.Errorf("reduce: %w", ctx.Err())
			}
			if dumpErr != nil {
				return nil, nil, fmt.Errorf("reduce: %w", dumpErr)
			}
			if !errors.Is(err, mrt.ErrTruncated) {
				return nil, nil, fmt.Errorf("reduce: %s: %w", f.Name, err)
			}
			log.Warn("truncated update file", "file", f.Name, "err", err)
			res.FileErrors = append(res.FileErrors, fmt.Sprintf("%s: %v", f.Name, err))
		}
		if st.Errors > 0 {
			res.FileErrors = append(res.FileErrors, fmt.Sprintf("%s: %d records failed to decode", f.Name, st.Errors))
		}
		if err != nil || st.Errors > 0 {
			bad = append(bad, f.T)
		}
		res.UpdatesDecoded += st.Updates + st.Withdrawals
		if o.betweenFiles {
			red.Seal()
		}
	}
	for next < len(dumps) {
		if err := nextDump(); err != nil {
			return nil, nil, fmt.Errorf("reduce: %w", err)
		}
	}
	res.gaps = ingest.CoverageGaps(updStarts, bad, ingest.DefaultUpdateEvery, start, end)
	if o.memprofile != "" {
		if err := writeHeapProfile(o.memprofile); err != nil {
			return nil, nil, err
		}
	}
	red.Flush()
	res.finish(red, in, counts)
	return res, in, nil
}

func (res *reduceResult) addDrift(f fileRef, d reduce.Drift) {
	dd := dumpDrift{File: f.Name, T: unixUTC(d.T), driftCounts: driftCounts{d.Equal, d.OnlyState, d.OnlyDump, d.Differ, d.Agreement()}}
	for _, p := range d.PerPeer {
		dd.PerPeer = append(dd.PerPeer, peerDriftJSON{
			Addr: p.Peer.Addr.String(), ASN: p.Peer.ASN,
			driftCounts: driftCounts{p.Equal, p.OnlyState, p.OnlyDump, p.Differ, p.Agreement()},
		})
	}
	res.Dumps = append(res.Dumps, dd)
	t := &res.Total
	t.Equal += d.Equal
	t.OnlyState += d.OnlyState
	t.OnlyDump += d.OnlyDump
	t.Differ += d.Differ
	t.Agreement = reduce.Drift{Equal: t.Equal, OnlyState: t.OnlyState, OnlyDump: t.OnlyDump, Differ: t.Differ}.Agreement()
}

// finish fills the totals and the projection. Changes are scaled to a full
// day by the update files applied.
func (res *reduceResult) finish(red *reduce.Reducer, in *reduce.Interner, counts map[netip.Prefix]int) {
	prefixes := red.Prefixes()
	res.Prefixes, res.InternedSets = len(prefixes), in.Len()
	type pfxCount struct {
		prefix  netip.Prefix
		changes int
	}
	var top []pfxCount
	for _, p := range prefixes {
		if set, _, _ := red.Current(p); set != 0 {
			res.Announced++
		}
		if n := counts[p]; n > 0 {
			top = append(top, pfxCount{prefix: p, changes: n})
		}
	}
	slices.SortFunc(top, func(a, b pfxCount) int {
		if a.changes != b.changes {
			return b.changes - a.changes
		}
		if c := a.prefix.Addr().Compare(b.prefix.Addr()); c != 0 {
			return c
		}
		return a.prefix.Bits() - b.prefix.Bits()
	})
	for _, pc := range top[:min(5, len(top))] {
		res.Top = append(res.Top, prefixChanges{pc.prefix.String(), pc.changes})
		res.TopChanges += pc.changes
	}
	// The first Change of a prefix is never to the empty set, so announced
	// prefixes = baseline + FromEmpty - ToEmpty.
	res.FromEmpty = res.Announced - res.Baseline + res.ToEmpty
	perDay := func(changes int) int64 {
		if res.UpdateFiles == 0 {
			return 0
		}
		return int64(float64(changes) * float64(res.UpdateFilesDay) / float64(res.UpdateFiles))
	}
	res.ChangesPerDay = perDay(res.Changes)
	res.E28 = res.ChangesPerDay * windowDays
	res.E28WithoutTop = perDay(res.Changes-res.TopChanges) * windowDays
	res.E28WithBaseline = res.E28 + int64(res.Baseline)
}

func printReduce(w io.Writer, res *reduceResult) error {
	var sb strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&sb, format, a...) }
	p("reduce: %s %s (%d peers, %d files)", res.Collector, res.Day, res.Peers, res.UpdateFiles)
	if res.InitRIB {
		p(" from %s to %s, init %s\n", res.From, res.To, res.InitDump)
	} else {
		p(" [cold start, no RIB init: inflated by initial announcements]\n")
	}
	p("updates decoded:   %d (all peers)\n", res.UpdatesDecoded)
	p("updates processed: %d (listed peers, in window)\n", res.UpdatesProcessed)
	p("records dropped:   %d before the window, %d at or after its end\n", res.DroppedBefore, res.DroppedAfter)
	p("late records:      %d\n", res.LateRecords)
	if res.InitRIB {
		p("baseline changes:  %d\n", res.Baseline)
	}
	p("changes emitted:   %d", res.Changes)
	if res.Resync {
		p(" (of those at a resync second: %d)", res.ResyncChanges)
	}
	p("\ndistinct prefixes: %d\n", res.Prefixes)
	p("interned sets:     %d\n", res.InternedSets)
	p("session resets:    %d\n", res.SessionResets)
	for _, f := range res.SkippedDumps {
		p("dump skipped:      %s\n", f)
	}
	p("top 5 prefixes by changes:\n")
	for i, pc := range res.Top {
		p("  %d. %s (%d)\n", i+1, pc.Prefix, pc.Changes)
	}
	_, err := io.WriteString(w, sb.String())
	return err
}

const phase3Heading = "## Measured union-level E (Phase 3)"

func renderPhase3(res *reduceResult) string {
	var sb strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&sb, format, a...) }
	p("%s\n\n", phase3Heading)
	p("local · %s · GOMAXPROCS=%d. `go run ./cmd/rrtool reduce -day %s` (%s); raw numbers, with drift per peer: `results/raw/reduce/reduce-%s.json`.\n\n",
		res.CPU, res.GOMAXPROCS, res.Day, res.GoVersion, res.Day)
	p("Window [%s, %s), %d peers, %d of %d update files, initialised from %s. ",
		res.From, res.To, res.Peers, res.UpdateFiles, res.UpdateFilesDay, res.InitDump)
	p("Agreement = equal / (equal + only state + only dump + differ) over (peer, prefix) pairs, measured just before each resync: records stamped before the dump's nominal time are applied, then compared.\n\n")
	p("| dump | equal | only state | only dump | differ | agreement %% |\n| --- | --- | --- | --- | --- | --- |\n")
	row := func(name string, c driftCounts) {
		p("| %s | %d | %d | %d | %d | %.6f |\n", name, c.Equal, c.OnlyState, c.OnlyDump, c.Differ, 100*c.Agreement)
	}
	for _, d := range res.Dumps {
		row(d.File, d.driftCounts)
	}
	row("all dumps", res.Total)
	p("\n")
	if len(res.MissingFiles) > 0 {
		p("Files missing (%d): %s.\n\n", len(res.MissingFiles), strings.Join(res.MissingFiles, ", "))
	}
	if len(res.SkippedDumps) > 0 {
		p("Dumps not applied (%d): %s.\n\n", len(res.SkippedDumps), strings.Join(res.SkippedDumps, "; "))
	}
	if len(res.FileErrors) > 0 {
		p("Update file errors (%d): %s.\n\n", len(res.FileErrors), strings.Join(res.FileErrors, "; "))
	}
	p("| measure | value |\n| --- | --- |\n")
	p("| updates decoded (all peers) | %d |\n", res.UpdatesDecoded)
	p("| updates processed (listed peers, in window) | %d |\n", res.UpdatesProcessed)
	p("| records dropped before the window / at or after its end | %d / %d |\n", res.DroppedBefore, res.DroppedAfter)
	p("| session resets (listed peers) | %d |\n", res.SessionResets)
	p("| baseline changes (announced prefixes at the init dump) | %d |\n", res.Baseline)
	p("| changes indexed, excluding the baseline | %d |\n", res.Changes)
	p("| of those, stamped at a resync second | %d |\n", res.ResyncChanges)
	p("| of those, to the empty set / from the empty set | %d / %d |\n", res.ToEmpty, res.FromEmpty)
	p("| **changes per day, excluding the baseline** | **%d** |\n", res.ChangesPerDay)
	p("| **projected %d-day E (changes per day x %d)** | **%d** |\n", windowDays, windowDays, res.E28)
	p("| the same without the %d prefixes with the most changes | %d |\n", len(res.Top), res.E28WithoutTop)
	p("| projected %d-day E plus one baseline | %d |\n", windowDays, res.E28WithBaseline)
	p("| fallback threshold | %d (projected E is %s) |\n", fallbackE, belowOrNot(res.E28))
	if res.Changes > 0 {
		top := make([]string, 0, len(res.Top))
		for _, pc := range res.Top {
			top = append(top, fmt.Sprintf("%s (%d)", pc.Prefix, pc.Changes))
		}
		p("\nThe %d prefixes with the most changes hold %.1f%% of them: %s. A projection from one day scales whatever flapped that day.\n",
			len(res.Top), 100*float64(res.TopChanges)/float64(res.Changes), strings.Join(top, ", "))
	}
	p("\nThe per-peer sums of section 6 are not an upper bound for this number, contrary to what that section says: they count announcements with a new origin and leave out withdrawals, while the index stores a Change when a prefix disappears and another when it returns.\n")
	return sb.String()
}

func belowOrNot(e int64) string {
	if e < fallbackE {
		return "below it"
	}
	return "not below it"
}

// writePhase3 writes the raw numbers and puts the section in day2-data.md,
// replacing the one a previous run left.
func writePhase3(out string, res *reduceResult, section string) error {
	rawDir := filepath.Join(out, "raw", "reduce")
	if err := os.MkdirAll(rawDir, 0o750); err != nil {
		return fmt.Errorf("reduce: %w", err)
	}
	b, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return fmt.Errorf("reduce: %w", err)
	}
	if err := os.WriteFile(filepath.Join(rawDir, "reduce-"+res.Day+".json"), append(b, '\n'), 0o644); err != nil { //nolint:gosec // committed evidence
		return fmt.Errorf("reduce: %w", err)
	}
	path := filepath.Join(out, "day2-data.md")
	old, err := os.ReadFile(path) //nolint:gosec // operator-supplied results directory
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reduce: %w", err)
	}
	if err := os.WriteFile(path, []byte(replaceSection(string(old), phase3Heading, section)), 0o644); err != nil { //nolint:gosec // committed evidence
		return fmt.Errorf("reduce: %w", err)
	}
	return nil
}

// replaceSection returns doc with the "## " section under heading replaced by
// section, or with section appended when there is none.
func replaceSection(doc, heading, section string) string {
	at := strings.Index("\n"+doc, "\n"+heading+"\n")
	if at < 0 {
		if doc = strings.TrimRight(doc, "\n"); doc == "" {
			return section
		}
		return doc + "\n\n" + section
	}
	rest := doc[at+len(heading):]
	end := strings.Index(rest, "\n## ")
	if end < 0 {
		return doc[:at] + section
	}
	return doc[:at] + section + rest[end:]
}
