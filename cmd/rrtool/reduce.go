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
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

type reduceOpts struct {
	root, collector, day, peersPath, out string
	initRIB, resync                      bool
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

type reduceEvent struct {
	u       mrt.Update
	s       mrt.StateChange
	isState bool
}

type decodedReduceFile struct {
	events []reduceEvent
	st     mrt.Stats
	err    error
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

func decodeReduceFile(ctx context.Context, path string, peerSet map[mrt.PeerKey]bool) decodedReduceFile {
	var df decodedReduceFile
	rc, err := mrt.Open(path)
	if err != nil {
		df.err = err
		return df
	}
	defer func() { _ = rc.Close() }() // read-only
	df.st, df.err = mrt.ReadUpdates(ctx, rc,
		func(u mrt.Update) error {
			if peerSet[u.Peer] {
				df.events = append(df.events, reduceEvent{u: u})
			}
			return nil
		},
		func(s mrt.StateChange) error {
			if peerSet[s.Peer] {
				df.events = append(df.events, reduceEvent{s: s, isState: true})
			}
			return nil
		},
	)
	return df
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

	From, To         string // the window [From, To) after alignment
	InitDump         string `json:",omitempty"`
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

// decodedRIB is one table dump, filtered to the listed peers.
type decodedRIB struct {
	file    fileRef
	entries []mrt.RIBEntry
	err     error
}

// decodeRIBFile reads a dump into buf. A dump that does not decode completely
// is an error: applying part of it would withdraw what is missing.
func decodeRIBFile(ctx context.Context, f fileRef, peerSet map[mrt.PeerKey]bool, buf []mrt.RIBEntry) decodedRIB {
	d := decodedRIB{file: f, entries: buf[:0]}
	rc, err := mrt.Open(f.path)
	if err != nil {
		d.err = err
		return d
	}
	defer func() { _ = rc.Close() }() // read-only
	if hint := int(f.Bytes / 4); cap(d.entries) < hint {
		// A bzip2 dump has about one entry per 4 compressed bytes. Reserving
		// once avoids growing a slice of more than 1 GB by copying.
		d.entries = make([]mrt.RIBEntry, 0, hint)
	}
	st, err := mrt.ReadRIB(ctx, rc, func(e mrt.RIBEntry) error {
		if peerSet[e.Peer] {
			d.entries = append(d.entries, e)
		}
		return nil
	})
	switch {
	case err != nil:
		d.err = err
	case st.Errors > 0:
		d.err = fmt.Errorf("%d records failed to decode", st.Errors)
	case st.RIBEntries == 0:
		d.err = errors.New("no RIB entries")
	}
	return d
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
	// A decoded dump is about 1.5 GB of live heap. At the default GC target
	// the process would peak at more than twice its live heap.
	defer debug.SetGCPercent(debug.SetGCPercent(25))
	res, err := reduceDay(ctx, o, day.UTC(), peers, log)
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

func reduceDay(ctx context.Context, o reduceOpts, day time.Time, peers []mrt.PeerKey, log *slog.Logger) (*reduceResult, error) {
	end := day.Add(24 * time.Hour)
	peerSet := make(map[mrt.PeerKey]bool, len(peers))
	for _, p := range peers {
		peerSet[p] = true
	}
	updFiles, updMissing := listFiles(o.root, o.collector, "updates", "UPDATES", day, end, 15*time.Minute)
	if len(updFiles) == 0 {
		return nil, fmt.Errorf("reduce: no update files found for %s on %s under %s", o.collector, o.day, o.root)
	}
	ribFiles, ribMissing := listFiles(o.root, o.collector, "rib", "RIBS", day, end, 2*time.Hour)

	res := &reduceResult{
		Where: "local", CPU: cpuModel(), GOMAXPROCS: runtime.GOMAXPROCS(0), GoVersion: runtime.Version(),
		Collector: o.collector, Day: o.day, Peers: len(peers), InitRIB: o.initRIB, Resync: o.resync,
		UpdateFilesDay: updatesPerDay, MissingFiles: updMissing,
	}

	// The window: [start, end), and the dumps to read inside it.
	start := day
	if o.initRIB {
		ribByTime, ribTimes := fileTimes(ribFiles)
		updByTime, updTimes := fileTimes(updFiles)
		initDump, times, err := reduce.Window(day, end, ribTimes, updTimes)
		if err != nil {
			return nil, err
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
	res.From, res.To, res.UpdateFiles = start.Format(time.RFC3339), end.Format(time.RFC3339), len(updFiles)

	in := reduce.NewInterner()
	counts := make(map[netip.Prefix]int)
	dumpSec := make(map[uint32]bool)
	red, err := reduce.New(peers, in, func(c reduce.Change) {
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
		return nil, err
	}

	workers := min(runtime.GOMAXPROCS(0), maxUpdateWorkers)
	g, gctx := errgroup.WithContext(ctx)
	sem := make(chan struct{}, workers)
	decoded := make([]chan decodedReduceFile, len(updFiles))
	for i := range decoded {
		decoded[i] = make(chan decodedReduceFile, 1)
	}
	g.Go(func() error {
		for i, f := range updFiles {
			select {
			case sem <- struct{}{}:
			case <-gctx.Done():
				return gctx.Err()
			}
			g.Go(func() error {
				decoded[i] <- decodeReduceFile(gctx, f.path, peerSet)
				return nil
			})
		}
		return nil
	})

	// Dumps are decoded one at a time, ahead of the reducer, into one buffer
	// that travels back through free: a dump is more than 1 GB decoded.
	ribs := make(chan decodedRIB)
	free := make(chan []mrt.RIBEntry, 1)
	free <- nil
	g.Go(func() error {
		for _, f := range dumps {
			var buf []mrt.RIBEntry
			select {
			case buf = <-free:
			case <-gctx.Done():
				return gctx.Err()
			}
			select {
			case ribs <- decodeRIBFile(gctx, f, peerSet, buf):
			case <-gctx.Done():
				return gctx.Err()
			}
		}
		return nil
	})

	// nextDump applies the next dump: the first one initialises the state
	// when -init-rib is set, the others resync it.
	next := 0
	nextDump := func() error {
		var d decodedRIB
		select {
		case d = <-ribs:
		case <-gctx.Done():
			return gctx.Err()
		}
		isInit := o.initRIB && next == 0
		next++
		defer func() { free <- d.entries }()
		if d.err != nil {
			if gctx.Err() != nil {
				return gctx.Err()
			}
			if isInit {
				return fmt.Errorf("init dump %s: %w", d.file.Name, d.err)
			}
			log.Warn("dump skipped", "file", d.file.Name, "err", d.err)
			res.SkippedDumps = append(res.SkippedDumps, fmt.Sprintf("%s: %v", d.file.Name, d.err))
			return nil
		}
		t := uint32(d.file.T.Unix()) //nolint:gosec // MRT time range
		if isInit {
			red.InitFromRIB(t, d.entries)
			log.Info("initialised", "dump", d.file.Name, "entries", len(d.entries))
			return nil
		}
		dumpSec[t] = true
		drift := red.Resync(t, d.entries)
		res.addDrift(d.file, drift)
		log.Info("resync", "dump", d.file.Name, "agreement", drift.Agreement())
		return nil
	}

	// The reducer: one goroutine, records in file order.
	g.Go(func() error {
		var prevT uint32
		for i, f := range updFiles {
			var df decodedReduceFile
			select {
			case df = <-decoded[i]:
			case <-gctx.Done():
				return gctx.Err()
			}
			<-sem
			if df.err != nil {
				if gctx.Err() != nil {
					return gctx.Err()
				}
				if !errors.Is(df.err, mrt.ErrTruncated) {
					return fmt.Errorf("%s: %w", f.Name, df.err)
				}
				log.Warn("truncated update file", "file", f.Name, "err", df.err)
				res.FileErrors = append(res.FileErrors, fmt.Sprintf("%s: %v", f.Name, df.err))
			}
			if df.st.Errors > 0 {
				res.FileErrors = append(res.FileErrors, fmt.Sprintf("%s: %d records failed to decode", f.Name, df.st.Errors))
			}
			res.UpdatesDecoded += df.st.Updates + df.st.Withdrawals
			for _, ev := range df.events {
				t := ev.u.T
				if ev.isState {
					t = ev.s.T
				}
				if o.initRIB && !reduce.InWindow(t, start, end) {
					if int64(t) < start.Unix() {
						res.DroppedBefore++
					} else {
						res.DroppedAfter++
					}
					continue
				}
				for next < len(dumps) && dumps[next].T.Unix() <= int64(t) {
					if err := nextDump(); err != nil {
						return err
					}
				}
				if t < prevT {
					res.LateRecords++
				}
				prevT = t
				if ev.isState {
					if ev.s.Old == mrt.StateEstablished && ev.s.New != mrt.StateEstablished {
						res.SessionResets++
					}
					red.ApplyState(ev.s)
					continue
				}
				res.UpdatesProcessed++
				red.ApplyUpdate(ev.u)
			}
		}
		for next < len(dumps) {
			if err := nextDump(); err != nil {
				return err
			}
		}
		red.Flush()
		return nil
	})
	if err := g.Wait(); err != nil {
		return nil, fmt.Errorf("reduce: %w", err)
	}
	res.finish(red, in, counts)
	return res, nil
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
