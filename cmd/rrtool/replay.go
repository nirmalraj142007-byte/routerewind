package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/fetch"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// Replay agreement (R38): the reducer replays a window, and just before it
// resyncs to each table dump, the (peer, prefix) pairs where its state and the
// dump disagree are counted and put into one category each.

const (
	replayTarget = 0.999
	// replayLookback is how long before a dump a session reset or a coverage
	// gap counts as its cause.
	replayLookback = 15 * 60 // seconds
	replaySamples  = 40      // unexplained pairs listed in the raw file
)

// The categories, in the order they are tried: a pair gets the first that
// applies.
const (
	catReset = iota
	catAddPath
	catGap
	catUnexplained
	numCategories
)

var categoryNames = [numCategories]string{"session reset", "add-path", "coverage gap", "unexplained"}

type replayOpts struct {
	reduce       reduceOpts
	window, lock string
	workers      int
	from, to     time.Time
}

func parseReplayFlags(args []string) (replayOpts, error) {
	o := replayOpts{reduce: reduceOpts{initRIB: true, resync: true, endDump: true}}
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	fs.StringVar(&o.reduce.root, "root", "data/raw", "raw data root")
	fs.StringVar(&o.reduce.collector, "collector", "route-views2", "RouteViews collector")
	fs.StringVar(&o.reduce.peersPath, "peers", "data/peers.json", "path to peers JSON file")
	fs.StringVar(&o.reduce.out, "out", "results", "results directory")
	fs.StringVar(&o.window, "window", "pinned", "window of the lock file to replay")
	fs.StringVar(&o.lock, "lock", "data/lock.json", "lock file")
	fs.IntVar(&o.workers, "workers", min(5, max(1, runtime.GOMAXPROCS(0)/2)), "table dumps decoded at once; 0 decodes everything in line with the reducer")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	switch {
	case fs.NArg() > 0:
		return o, fmt.Errorf("replay: unexpected arguments: %v", fs.Args())
	case o.workers < 0:
		return o, errors.New("replay: -workers must not be negative")
	}
	return o, nil
}

// lockWindow returns the named window of a lock file.
func lockWindow(path, name string) (from, to time.Time, err error) {
	l, err := fetch.ReadLock(path)
	if err != nil {
		return from, to, err
	}
	w, ok := l.Windows[name]
	if !ok {
		return from, to, fmt.Errorf("%s has no window %q", path, name)
	}
	return w.From.UTC(), w.To.UTC(), nil
}

// investigationFile is a note written by hand beside the report. The replay
// never writes it; the report links to it when it is there.
const investigationFile = "replay-investigation.md"

// driftKinds counts disagreeing pairs by how they disagree.
type driftKinds struct {
	OnlyState, OnlyDump, Differ int
}

func (k *driftKinds) add(o driftKinds) {
	k.OnlyState += o.OnlyState
	k.OnlyDump += o.OnlyDump
	k.Differ += o.Differ
}

func (k driftKinds) total() int { return k.OnlyState + k.OnlyDump + k.Differ }

type replaySample struct {
	T           string
	Addr        string
	ASN         uint32
	Prefix      string
	State, Dump uint32 // origins; 0 = not announced
	t           uint32
}

// drifts sorts the disagreements into categories as the reducer reports them.
// Whether a coverage gap explains a pair is only known once every file has
// been read, so those that are not a session reset or add-path wait in
// catUnexplained until resolve.
type drifts struct {
	states  map[mrt.PeerKey][]uint32 // times of each peer's session state changes
	dumps   map[uint32]*[numCategories]driftKinds
	peers   map[mrt.PeerKey]*[numCategories]driftKinds
	peerAt  map[uint32]map[mrt.PeerKey]driftKinds // the unexplained of each dump and peer
	samples []replaySample
}

func newDrifts() *drifts {
	return &drifts{
		states: make(map[mrt.PeerKey][]uint32),
		dumps:  make(map[uint32]*[numCategories]driftKinds),
		peers:  make(map[mrt.PeerKey]*[numCategories]driftKinds),
		peerAt: make(map[uint32]map[mrt.PeerKey]driftKinds),
	}
}

func (d *drifts) stateChange(s mrt.StateChange) { d.states[s.Peer] = append(d.states[s.Peer], s.T) }

// hadStateChange reports whether p had a state change in the lookback before t.
func (d *drifts) hadStateChange(p mrt.PeerKey, t uint32) bool {
	return slices.ContainsFunc(d.states[p], func(at uint32) bool {
		return at < t && int64(at) >= int64(t)-replayLookback
	})
}

func (d *drifts) disagree(t uint32, x reduce.Disagreement) {
	var k driftKinds
	switch {
	case x.Dump == 0:
		k.OnlyState = 1
	case x.State == 0:
		k.OnlyDump = 1
	default:
		k.Differ = 1
	}
	cat := catUnexplained
	switch {
	case d.hadStateChange(x.Peer, t):
		cat = catReset
	case x.AddPath:
		cat = catAddPath
	}
	if d.dumps[t] == nil {
		d.dumps[t] = new([numCategories]driftKinds)
	}
	if d.peers[x.Peer] == nil {
		d.peers[x.Peer] = new([numCategories]driftKinds)
	}
	d.dumps[t][cat].add(k)
	d.peers[x.Peer][cat].add(k)
	if cat != catUnexplained {
		return
	}
	if d.peerAt[t] == nil {
		d.peerAt[t] = make(map[mrt.PeerKey]driftKinds)
	}
	n := d.peerAt[t][x.Peer]
	n.add(k)
	d.peerAt[t][x.Peer] = n
	// A few of each dump, so the list is not all one dump's.
	if n.total() == 1 {
		d.samples = append(d.samples, replaySample{
			T: unixUTC(t), t: t, Addr: x.Peer.Addr.String(), ASN: x.Peer.ASN,
			Prefix: x.Prefix.String(), State: x.State, Dump: x.Dump,
		})
	}
}

// gapBefore reports whether a coverage gap overlaps the lookback before t.
func gapBefore(gaps []index.Interval, t uint32) bool {
	return slices.ContainsFunc(gaps, func(g index.Interval) bool {
		return g.Start < t && int64(g.End) > int64(t)-replayLookback
	})
}

// resolve moves the unexplained pairs of dumps a coverage gap precedes into
// catGap.
func (d *drifts) resolve(gaps []index.Interval) {
	for t, cats := range d.dumps {
		if !gapBefore(gaps, t) {
			continue
		}
		cats[catGap].add(cats[catUnexplained])
		cats[catUnexplained] = driftKinds{}
		for p, k := range d.peerAt[t] {
			d.peers[p][catGap].add(k)
			u := &d.peers[p][catUnexplained]
			u.OnlyState -= k.OnlyState
			u.OnlyDump -= k.OnlyDump
			u.Differ -= k.Differ
		}
	}
	d.samples = slices.DeleteFunc(d.samples, func(s replaySample) bool { return gapBefore(gaps, s.t) })
	// Spread the kept samples over the window.
	slices.SortStableFunc(d.samples, func(a, b replaySample) int { return int(a.t) - int(b.t) })
	if n := len(d.samples); n > replaySamples {
		kept := make([]replaySample, 0, replaySamples)
		for i := range replaySamples {
			kept = append(kept, d.samples[i*n/replaySamples])
		}
		d.samples = kept
	}
}

type replayCategory struct {
	Name string
	driftKinds
	Pairs int
}

func categoriesOf(cats *[numCategories]driftKinds) []replayCategory {
	out := make([]replayCategory, numCategories)
	for i := range out {
		out[i].Name = categoryNames[i]
		if cats != nil {
			out[i].driftKinds = cats[i]
			out[i].Pairs = cats[i].total()
		}
	}
	return out
}

type replayDump struct {
	File string
	T    string
	driftCounts
	Categories []replayCategory `json:",omitempty"`
}

type replayPeer struct {
	Addr string
	ASN  uint32
	driftCounts
	DumpsBelowTarget int
	MinAgreement     float64
	Categories       []replayCategory
}

// replayReport is the raw evidence file.
type replayReport struct {
	Where      string
	CPU        string
	GOMAXPROCS int
	GoVersion  string
	Command    string
	Collector  string
	Window     string
	From, To   string
	Peers      int
	Workers    int
	Wall       string

	UpdateFiles      int
	UpdatesProcessed int
	SessionResets    int
	MissingFiles     []string
	FileErrors       []string
	SkippedDumps     []string
	CoverageGaps     []string

	Target           float64
	DumpsCompared    int
	Total            driftCounts
	OverallPass      bool
	DumpsBelowTarget int
	EveryDumpPass    bool
	Min, Max         float64
	Median           float64
	MinAt, MaxAt     string
	Categories       []replayCategory
	PerPeer          []replayPeer
	Unexplained      []replaySample
	Dumps            []replayDump
}

func pairs(c driftCounts) int { return c.Equal + c.OnlyState + c.OnlyDump + c.Differ }

// medianOf is the median of a non-empty sorted slice.
func medianOf(s []float64) float64 {
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// buildReplayReport summarises a finished reduction and its drifts. d must
// have been resolved.
func buildReplayReport(res *reduceResult, d *drifts) (*replayReport, error) {
	if len(res.Dumps) == 0 {
		return nil, errors.New("no table dump was compared")
	}
	r := &replayReport{
		Where: res.Where, CPU: res.CPU, GOMAXPROCS: res.GOMAXPROCS, GoVersion: res.GoVersion,
		Collector: res.Collector, From: res.From, To: res.To, Peers: res.Peers,
		UpdateFiles: res.UpdateFiles, UpdatesProcessed: res.UpdatesProcessed, SessionResets: res.SessionResets,
		MissingFiles: res.MissingFiles, FileErrors: res.FileErrors, SkippedDumps: res.SkippedDumps,
		Target: replayTarget, DumpsCompared: len(res.Dumps), Total: res.Total, Unexplained: d.samples,
	}
	for _, g := range res.gaps {
		r.CoverageGaps = append(r.CoverageGaps, unixUTC(g.Start)+" to "+unixUTC(g.End))
	}
	r.OverallPass = res.Total.Agreement >= replayTarget

	var total [numCategories]driftKinds
	var all []float64
	peers := make(map[mrt.PeerKey]*replayPeer)
	var order []mrt.PeerKey
	for i, dd := range res.Dumps {
		t, err := time.Parse(time.RFC3339, dd.T)
		if err != nil {
			return nil, fmt.Errorf("dump time: %w", err)
		}
		cats := d.dumps[uint32(t.Unix())] //nolint:gosec // MRT time range
		rd := replayDump{File: dd.File, T: dd.T, driftCounts: dd.driftCounts}
		if cats != nil {
			rd.Categories = categoriesOf(cats)
			for c := range total {
				total[c].add(cats[c])
			}
		}
		r.Dumps = append(r.Dumps, rd)
		all = append(all, dd.Agreement)
		if dd.Agreement < replayTarget {
			r.DumpsBelowTarget++
		}
		if i == 0 || dd.Agreement < r.Min {
			r.Min, r.MinAt = dd.Agreement, dd.T
		}
		if i == 0 || dd.Agreement > r.Max {
			r.Max, r.MaxAt = dd.Agreement, dd.T
		}
		for _, p := range dd.PerPeer {
			addr, err := netip.ParseAddr(p.Addr)
			if err != nil {
				return nil, fmt.Errorf("peer address: %w", err)
			}
			key := mrt.PeerKey{Addr: addr, ASN: p.ASN}
			rp := peers[key]
			if rp == nil {
				rp = &replayPeer{Addr: p.Addr, ASN: p.ASN, MinAgreement: 1, Categories: categoriesOf(d.peers[key])}
				peers[key], order = rp, append(order, key)
			}
			rp.Equal += p.Equal
			rp.OnlyState += p.OnlyState
			rp.OnlyDump += p.OnlyDump
			rp.Differ += p.Differ
			rp.MinAgreement = min(rp.MinAgreement, p.Agreement)
			if p.Agreement < replayTarget {
				rp.DumpsBelowTarget++
			}
		}
	}
	slices.Sort(all)
	r.Median = medianOf(all)
	r.EveryDumpPass = r.DumpsBelowTarget == 0
	r.Categories = categoriesOf(&total)
	for _, k := range order {
		p := peers[k]
		p.Agreement = reduce.Drift{Equal: p.Equal, OnlyState: p.OnlyState, OnlyDump: p.OnlyDump, Differ: p.Differ}.Agreement()
		r.PerPeer = append(r.PerPeer, *p)
	}
	return r, nil
}

// pct prints a fraction as a percentage, cut (not rounded) to six decimals, so
// that a figure with any disagreement never reads as 100.
func pct(f float64) string { return fmt.Sprintf("%.6f%%", math.Floor(f*1e8)/1e6) }

func verdict(pass bool) string {
	if pass {
		return "PASS"
	}
	return "FAIL"
}

func renderReplay(r *replayReport, rawPath string, investigation bool) string {
	var sb strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&sb, format, a...) }
	p("# Replay agreement (R38)\n\n")
	p("%s · %s · GOMAXPROCS=%d · %s · %s [%s, %s) · %d peers · wall %s\n",
		r.Where, r.CPU, r.GOMAXPROCS, r.GoVersion, r.Collector, r.From, r.To, r.Peers, r.Wall)
	p("`%s`; raw numbers, every dump included: `%s`.\n\n", r.Command, filepath.ToSlash(rawPath))
	p("**Overall agreement: %s** (%d equal of %d compared (peer, prefix) pairs, %d dumps). Target >= %.1f%%: **%s**.\n",
		pct(r.Total.Agreement), r.Total.Equal, pairs(r.Total), r.DumpsCompared, 100*r.Target, verdict(r.OverallPass))
	p("**At every dump (R38 as written): %s** (%d of %d dumps below the target).\n\n",
		verdict(r.EveryDumpPass), r.DumpsBelowTarget, r.DumpsCompared)
	if investigation {
		p("Investigation of dumps below the target, written by hand: [%s](%s).\n\n", investigationFile, investigationFile)
	}
	p("| per dump | agreement | dump time |\n| --- | --- | --- |\n")
	p("| min | %s | %s |\n| median | %s | |\n| max | %s | %s |\n\n", pct(r.Min), r.MinAt, pct(r.Median), pct(r.Max), r.MaxAt)

	disagree := 0
	for _, c := range r.Categories {
		disagree += c.Pairs
	}
	p("| category | pairs | share | only in replay | only in dump | different origin |\n| --- | --- | --- | --- | --- | --- |\n")
	row := func(name string, k driftKinds) {
		share := 0.0
		if disagree > 0 {
			share = 100 * float64(k.total()) / float64(disagree)
		}
		p("| %s | %d | %.1f%% | %d | %d | %d |\n", name, k.total(), share, k.OnlyState, k.OnlyDump, k.Differ)
	}
	var sum driftKinds
	for _, c := range r.Categories {
		row(c.Name, c.driftKinds)
		sum.add(c.driftKinds)
	}
	row("all disagreements", sum)

	p("\n## Per peer\n\n")
	p("| peer | ASN | agreement | worst dump | dumps below target | session reset | add-path | coverage gap | unexplained |\n")
	p("| --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	for _, x := range r.PerPeer {
		p("| %s | %d | %s | %s | %d | %d | %d | %d | %d |\n", x.Addr, x.ASN, pct(x.Agreement), pct(x.MinAgreement), x.DumpsBelowTarget,
			x.Categories[catReset].Pairs, x.Categories[catAddPath].Pairs, x.Categories[catGap].Pairs, x.Categories[catUnexplained].Pairs)
	}

	worst := slices.Clone(r.Dumps)
	slices.SortStableFunc(worst, func(a, b replayDump) int {
		switch {
		case a.Agreement < b.Agreement:
			return -1
		case a.Agreement > b.Agreement:
			return 1
		}
		return 0
	})
	p("\n## Lowest dumps\n\n| dump | agreement | only in replay | only in dump | different origin |\n| --- | --- | --- | --- | --- |\n")
	for _, x := range worst[:min(10, len(worst))] {
		p("| %s | %s | %d | %d | %d |\n", x.File, pct(x.Agreement), x.OnlyState, x.OnlyDump, x.Differ)
	}

	p("\n## How it is measured\n\n")
	p("- The reducer is initialised from the first dump of the window. At each later 2-hourly dump, the one stamped at the window's end included, the updates stamped before the dump's time are applied, the state is compared with the dump, and the state is then replaced by the dump. So each figure is the drift of at most the two hours since the previous dump, not of the whole window.\n")
	p("- A pair is a (listed peer, prefix) with a route in the replayed state, in the dump, or in both. Equal means the same origin AS; the rest of the AS path is not compared. Agreement = equal / all pairs. Most pairs do not change in two hours, so the figure says how much of the table is right, not what share of the changes was caught.\n")
	p("- Each disagreeing pair is put into the first category that applies: session reset (that peer had a state change in the %d minutes before the dump), add-path (the dump holds more than one path for that peer and prefix), coverage gap (a gap overlaps the %d minutes before the dump), unexplained. A category says what happened near the pair, not a proven cause.\n",
		replayLookback/60, replayLookback/60)
	p("- Input: %d update files, %d listed peers' updates, %d session resets (leaving Established); %d files missing, %d file errors, %d dumps skipped, %d coverage gaps.\n",
		r.UpdateFiles, r.UpdatesProcessed, r.SessionResets, len(r.MissingFiles), len(r.FileErrors), len(r.SkippedDumps), len(r.CoverageGaps))
	for _, s := range slices.Concat(r.MissingFiles, r.FileErrors, r.SkippedDumps, r.CoverageGaps) {
		p("  - %s\n", s)
	}
	p("\nRouteViews data is licensed CC BY 4.0 (University of Oregon RouteViews).\n")
	return sb.String()
}

// replayWindow reduces [from, to) and sorts every disagreement with a dump into its
// category.
func replayWindow(ctx context.Context, o replayOpts, peers []mrt.PeerKey, log *slog.Logger) (*replayReport, error) {
	ro := o.reduce
	ro.day = o.from.Format("2006-01-02")
	if o.workers > 0 {
		var stop func()
		ro, stop = prefetchReduce(ctx, ro, o.from, o.to, peers, o.workers)
		defer stop()
	}
	d := newDrifts()
	ro.onDisagree = d.disagree
	read := ro.updates
	if read == nil {
		read = func(ctx context.Context, f fileRef, peerSet map[mrt.PeerKey]bool, onUpdate func(mrt.Update) error, onState func(mrt.StateChange) error) (mrt.Stats, error) {
			return streamUpdates(ctx, f.path, peerSet, onUpdate, onState)
		}
	}
	ro.updates = func(ctx context.Context, f fileRef, peerSet map[mrt.PeerKey]bool, onUpdate func(mrt.Update) error, onState func(mrt.StateChange) error) (mrt.Stats, error) {
		return read(ctx, f, peerSet, onUpdate, func(s mrt.StateChange) error {
			d.stateChange(s)
			return onState(s)
		})
	}

	began := time.Now()
	res, _, err := reduceWindow(ctx, ro, o.from, o.to, peers, nil, log)
	if err != nil {
		return nil, err
	}
	d.resolve(res.gaps)
	r, err := buildReplayReport(res, d)
	if err != nil {
		return nil, err
	}
	r.Window, r.Workers, r.Wall = o.window, o.workers, time.Since(began).Round(time.Second).String()
	return r, nil
}

func runReplay(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	o, err := parseReplayFlags(args)
	if err != nil {
		return err
	}
	if o.from, o.to, err = lockWindow(o.lock, o.window); err != nil {
		return fmt.Errorf("replay: %w", err)
	}
	peers, err := loadPeers(o.reduce.peersPath)
	if err != nil {
		return err
	}
	r, err := replayWindow(ctx, o, peers, log)
	if err != nil {
		return fmt.Errorf("replay: %w", err)
	}
	r.Command = "go run ./cmd/rrtool replay -window " + o.window

	dir := filepath.Join(o.reduce.out, "raw", "replay")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("replay: %w", err)
	}
	rawPath := filepath.Join(dir, time.Now().UTC().Format("2006-01-02")+"-local.json")
	b, err := json.MarshalIndent(r, "", " ")
	if err != nil {
		return fmt.Errorf("replay: %w", err)
	}
	if err := os.WriteFile(rawPath, append(b, '\n'), 0o644); err != nil { //nolint:gosec // committed evidence
		return fmt.Errorf("replay: %w", err)
	}
	_, noNote := os.Stat(filepath.Join(o.reduce.out, investigationFile)) //nolint:gosec // under the operator-supplied out dir
	text := renderReplay(r, rawPath, noNote == nil)
	if err := os.WriteFile(filepath.Join(o.reduce.out, "replay.md"), []byte(text), 0o644); err != nil { //nolint:gosec // committed evidence
		return fmt.Errorf("replay: %w", err)
	}
	if _, err := fmt.Fprintf(stdout, "replay: local · %d dumps · agreement %s · %s overall, %s at every dump (%d below) · %s\nwrote %s and %s\n",
		r.DumpsCompared, pct(r.Total.Agreement), verdict(r.OverallPass), verdict(r.EveryDumpPass), r.DumpsBelowTarget, r.Wall,
		filepath.Join(o.reduce.out, "replay.md"), rawPath); err != nil {
		return fmt.Errorf("replay: %w", err)
	}
	return nil
}
