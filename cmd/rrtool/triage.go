package main

// rrtool triage: the detector on the pinned 28-day local index, ranked by
// v2.3 (60 s window), and evidence for the top 20 (blueprint §10, W4, R5).
//
//	rrtool triage -size 28d
//
//  1. The local index is the current generation of the "prod" prefix in the
//     directory store (ingest of the pinned window), IPv4 only.
//  2. Detect over its whole window. For the conflicts that began inside it:
//     Novel (3 days of history before the window), Spread (replay of the
//     window's first dump and update files) and the CAIDA relations, exactly
//     as rrtool rank2 computes them; ranked by detect.RankV2 at 60 s.
//     ranking.go, ranking_v2.go and the signals are not touched.
//  3. For the top 20: duration, peers_seen, whether the conflict existed at
//     the window start (never, by construction), how many prefixes the child
//     origin announces in the window, whether the ancestor's origin also
//     announces the child at other times, and a proposed category.
//  4. Appends "28-day window: top 20 (triage)" to results/detector.md (an
//     earlier section of that name is replaced), writes
//     results/raw/detector/triage-28d-local.json and
//     conflicts/current/gen-<gen>.json (store and bucket); with
//     -conflicts-rev R, triage-28d-rR-local.json and gen-<gen>.rR.json,
//     new names that leave the earlier files as they are.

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
	"slices"
	"strings"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/bench"
	"github.com/nirmalraj142007-byte/routerewind/internal/detect"
	"github.com/nirmalraj142007-byte/routerewind/internal/fetch"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/ingest"
	"github.com/nirmalraj142007-byte/routerewind/internal/manifest"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

const triageHeading = "28-day window: top 20 (triage)"

// triageV2Commit registered propose v2's thresholds, before the run that
// used them.
const triageV2Commit = "066b75a"

type triageOpts struct {
	rank2Opts
	prefix           string
	days, listN, top int
	rev              uint64
}

func parseTriageFlags(args []string) (triageOpts, error) {
	var o triageOpts
	fs := flag.NewFlagSet("triage", flag.ContinueOnError)
	fs.StringVar(&o.root, "root", "data/raw", "raw data root")
	fs.StringVar(&o.collector, "collector", "route-views2", "RouteViews collector")
	fs.StringVar(&o.storeDir, "store", "data/store", "directory store holding the prod prefix")
	fs.StringVar(&o.prefix, "prefix", "prod", "store prefix of the 28-day index")
	fs.StringVar(&o.peersPath, "peers", "data/peers.json", "peers of the 28-day window")
	fs.StringVar(&o.lockPath, "lock", "data/lock.json", "lock file")
	fs.StringVar(&o.out, "out", "results", "results directory")
	fs.StringVar(&o.asrel, "asrel", "20261101.as-rel.txt.bz2", "CAIDA as-rel file under <root>/caida: the latest published before the window start")
	fs.StringVar(&o.as2org, "as2org", "20261101.as-org2info.txt.gz", "CAIDA as-org2info file under <root>/caida")
	fs.IntVar(&o.historyDays, "history-days", 3, "Novel lookback before the window, in days")
	fs.IntVar(&o.top, "top", 20, "conflicts given evidence")
	fs.IntVar(&o.listN, "list", 1000, "conflicts in the served file (the top of the ranking)")
	fs.StringVar(&o.bucket, "bucket", os.Getenv("RR_BUCKET"), "bucket for the conflicts file (default $RR_BUCKET, else BUCKET in .env.gcp)")
	fs.BoolVar(&o.upload, "upload", true, "upload the conflicts file to the bucket")
	fs.Uint64Var(&o.rev, "conflicts-rev", 0, "revision of the served file: a new object conflicts/current/gen-<gen>.r<rev>.json (0: gen-<gen>.json)")
	size := fs.String("size", "28d", "window size")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("triage: unexpected arguments: %v", fs.Args())
	}
	var err error
	if o.days, err = bench.ParseSize(*size); err != nil {
		return o, fmt.Errorf("triage: %w", err)
	}
	return o, nil
}

// evidence is the triage record of one top conflict.
type evidence struct {
	Rank          int      `json:"rank"`
	Child         string   `json:"child"`
	ChildOrigins  []uint32 `json:"child_origins"`
	NewOrigins    []uint32 `json:"new_origins"`
	Ancestor      string   `json:"ancestor"`
	AncOrigins    []uint32 `json:"ancestor_origins"`
	Start         string   `json:"start"`
	End           string   `json:"end"`
	DurationS     int64    `json:"duration_s"`
	PeersSeen     uint8    `json:"peers_seen"`
	Spread60      uint8    `json:"spread_60s"`
	ExistedAtOpen bool     `json:"existed_at_window_start"`
	Novel         bool     `json:"novel"`
	Linked        bool     `json:"linked_by_paths_60s"`
	CAIDARelated  bool     `json:"caida_related"`
	// Prefixes each new origin announces (any event with the origin in the set)
	// in the window.
	OriginPrefixes map[string]int `json:"new_origin_prefixes_in_window"`
	AncAlsoOther   bool           `json:"ancestor_origin_also_announces_child_at_other_times"`
	AncOtherSecs   int64          `json:"ancestor_origin_other_seconds"`
	// SerialCovers: the most distinct covering origin sets that one new
	// origin's short conflicts (under triageShortS) sit under in the window.
	SerialCovers int `json:"new_origin_short_conflict_covers"`
	// CoverFanout: distinct new origins of the unrelated conflicts under this
	// conflict's covering prefix in the window.
	CoverFanout int    `json:"cover_unrelated_new_origins"`
	Category    string `json:"proposed_category"`
	Reason      string `json:"proposed_reason"`
}

type triageReport struct {
	Where       string `json:"where"`
	CPU         string `json:"cpu"`
	GoVersion   string `json:"go_version"`
	GeneratedAt string `json:"generated_at"`
	HEAD        string `json:"head"`
	Ranking     string `json:"ranking"`
	Heuristic   string `json:"triage_heuristic"`
	Window      string `json:"window"`
	Gen         uint64 `json:"prod_generation"`
	Revision    uint64 `json:"conflicts_revision,omitempty"`
	Peers       int    `json:"peers"`
	InputFiles  int    `json:"input_files_verified"`
	Prefixes    int    `json:"prefixes"`
	Events      int    `json:"events"`

	History historyInfo `json:"novel_history"`
	CAIDA   caidaInfo   `json:"caida"`
	Replay  []string    `json:"replay_notes"`

	N               int `json:"n_conflicts"`
	NInWindow       int `json:"n_began_in_window"`
	NNovel          int `json:"n_novel"`
	NUnrelated      int `json:"n_unrelated_60s"`
	NUnrelatedNovel int `json:"n_unrelated_novel_60s"`

	// The ranked conflicts that tie with rank 1 on every v2.3 key (unrelated,
	// novel, Spread60); v2.3 orders them by start time.
	TopTie       int    `json:"top_tie_size"`
	TopTieSpread uint8  `json:"top_tie_spread_60s"`
	TopTieFirst  string `json:"top_tie_first_start"`
	TopTieLast   string `json:"top_tie_last_start"`

	DetectSeconds float64    `json:"detect_wall_seconds"`
	ReplaySeconds float64    `json:"replay_wall_seconds"`
	Top           []evidence `json:"top"`
	Objects       []string   `json:"objects_written"`
}

func runTriage(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	o, err := parseTriageFlags(args)
	if err != nil {
		return err
	}
	o.log = log
	peers, err := loadPeers(o.peersPath)
	if err != nil {
		return err
	}
	_, _, head, _ := provenance(ctx)
	rep := &triageReport{Where: "local", CPU: cpuModel(), GoVersion: runtime.Version(), GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		HEAD: head.Hash, Ranking: "v2.3 (internal/detect/ranking_v2.go, registered in " + rankingV23Commit + "), 60 s window", Peers: len(peers), Revision: o.rev,
		Heuristic: "propose v2 (cmd/rrtool/triage.go, thresholds registered in " + triageV2Commit + ")"}

	st, err := store.NewDir(o.storeDir)
	if err != nil {
		return err
	}
	m, _, err := manifest.Read(ctx, st, manifest.Name(o.prefix))
	if err != nil {
		return fmt.Errorf("triage: %w", err)
	}
	if m.Current.Gen == 0 {
		return fmt.Errorf("triage: no generation under %q in %s", o.prefix, o.storeDir)
	}
	want := make([]string, 0, len(peers))
	for _, p := range peers {
		want = append(want, fmt.Sprintf("%s AS%d", p.Addr, p.ASN))
	}
	if !slices.Equal(m.Peers, want) {
		return fmt.Errorf("triage: %s lists other peers than the manifest's %q", o.peersPath, o.prefix)
	}
	full, err := loadRef(ctx, st, m.Current)
	if err != nil {
		return err
	}
	if got := (full.End - full.Base) / 86400; int(got) != o.days {
		return fmt.Errorf("triage: the index spans %d days, -size says %d", got, o.days)
	}
	ix, _, err := ipv4Only(full)
	if err != nil {
		return err
	}
	o.from, o.to = time.Unix(ix.Base, 0).UTC(), time.Unix(ix.End, 0).UTC()
	rep.Gen, rep.Prefixes, rep.Events = ix.Gen, len(ix.Prefixes), len(ix.Ev)
	rep.Window = o.from.Format(time.RFC3339) + " to " + o.to.Format(time.RFC3339)
	log.Info("triage: index", "gen", ix.Gen, "window", rep.Window, "P", rep.Prefixes, "E", rep.Events)

	// Inputs, checked against the lock.
	src := ingest.DirSource{Root: o.root, Collector: o.collector}
	files, err := verifyInputs(ctx, src, detectOpts{lockPath: o.lockPath, root: o.root, collector: o.collector, from: o.from, to: o.to})
	if err != nil {
		return err
	}
	rep.InputFiles = len(files)
	lock, err := fetch.ReadLock(o.lockPath)
	if err != nil {
		return fmt.Errorf("triage: %w", err)
	}
	sums := lock.Checksums()
	var hist *detect.History
	if o.historyDays > 0 {
		if hist, rep.History, err = readHistory(ctx, src, sums, o.root, o.collector, o.from, o.historyDays, peers); err != nil {
			return err
		}
		log.Info("triage: history", "files", rep.History.Files, "pairs", rep.History.Pairs)
	}
	rel, cinfo, err := loadRelations(ctx, sums, o.root, o.asrel, o.as2org)
	if err != nil {
		return err
	}
	rep.CAIDA = cinfo

	// Detect.
	began := time.Now()
	cs, _, err := detect.Detect(ctx, ix, o.from.Unix(), o.to.Unix(), detect.Options{})
	if err != nil {
		return fmt.Errorf("triage: %w", err)
	}
	rep.DetectSeconds = time.Since(began).Seconds()
	ws := o.from.Unix()
	var in []detect.Conflict
	for _, c := range cs {
		if c.Start > ws {
			in = append(in, c)
		}
	}
	rep.N, rep.NInWindow = len(cs), len(in)
	log.Info("triage: detected", "conflicts", rep.N, "began_in_window", rep.NInWindow)

	// Signals.
	novel := detect.Novel(ix, in, hist)
	inputs := make([]detect.SpreadInput, len(in))
	for i, c := range in {
		inputs[i] = detect.SpreadInput{Child: ix.Prefix(uint32(c.Child)), Start: c.Start, New: detect.NewOrigins(ix, c), Anc: setASNs(ix, c.AncSet)} //nolint:gosec // ids >= 0
	}
	tr := detect.NewSpreadTracker(inputs, len(peers))
	vrep := &v2Report{}
	began = time.Now()
	if _, err := replay(ctx, src, o.rank2Opts, peers, tr, v2Incident{}, vrep, func(netip.Prefix, uint32) {}); err != nil {
		return err
	}
	rep.ReplaySeconds = time.Since(began).Seconds()
	rep.Replay = vrep.Replay
	spread := tr.Result()
	feats := make([]detect.V2, len(in))
	for i := range in {
		f := detect.V2{Novel: novel[i], Spread: spread[i].Spread, Related: spread[i].Related, Linked: spread[i].Linked,
			Outside: rel.RelatedAny(inputs[i].New, inputs[i].Anc)}
		feats[i] = f
		if f.Novel {
			rep.NNovel++
		}
		if !f.Linked[detect.Spread60] && !f.Outside {
			rep.NUnrelated++
			if f.Novel {
				rep.NUnrelatedNovel++
			}
		}
	}
	ranked := detect.RankV2(in, feats, ws, detect.Spread60)
	if len(ranked) > 0 {
		key := func(f detect.V2) [3]int {
			b := func(v bool) int {
				if v {
					return 1
				}
				return 0
			}
			return [3]int{b(!f.Linked[detect.Spread60] && !f.Outside), b(f.Novel), int(f.Spread[detect.Spread60])}
		}
		k0 := key(ranked[0].F)
		for _, r := range ranked {
			if key(r.F) != k0 {
				break
			}
			rep.TopTie++
			rep.TopTieLast = unixRFC(r.C.Start)
		}
		rep.TopTieSpread, rep.TopTieFirst = ranked[0].F.Spread[detect.Spread60], unixRFC(ranked[0].C.Start)
	}
	idx := map[detect.Conflict]int{}
	for i, c := range in {
		idx[c] = i
	}

	// Evidence for the top conflicts.
	top := ranked[:min(o.top, len(ranked))]
	targets := map[uint32]bool{}
	for _, r := range top {
		for _, a := range inputs[idx[r.C]].New {
			targets[a] = true
		}
	}
	announced := originPrefixCounts(ix, targets)
	newOf := make([][]uint32, len(in))
	for i := range in {
		newOf[i] = inputs[i].New
	}
	serial, fanout := triageSignals(in, feats, newOf)
	for _, r := range top {
		i := idx[r.C]
		ev := evidence{
			Rank: r.Rank, Child: inputs[i].Child.String(), ChildOrigins: setASNs(ix, r.C.ChildSet), NewOrigins: inputs[i].New,
			Ancestor: ix.Prefix(uint32(r.C.Ancestor)).String(), AncOrigins: inputs[i].Anc, //nolint:gosec // ids >= 0
			Start: unixRFC(r.C.Start), End: unixRFC(r.C.End), DurationS: r.C.End - r.C.Start, PeersSeen: r.C.PeersSeen,
			Spread60: r.F.Spread[detect.Spread60], ExistedAtOpen: r.C.Start <= ws, Novel: r.F.Novel,
			Linked: r.F.Linked[detect.Spread60], CAIDARelated: r.F.Outside, OriginPrefixes: map[string]int{},
		}
		for _, a := range inputs[i].New {
			ev.OriginPrefixes[fmt.Sprintf("AS%d", a)] = announced[a]
		}
		ev.AncOtherSecs = ancestorOtherSeconds(ix, r.C, inputs[i].Anc)
		ev.AncAlsoOther = ev.AncOtherSecs > 0
		for _, a := range inputs[i].New {
			ev.SerialCovers = max(ev.SerialCovers, serial[a])
		}
		ev.CoverFanout = fanout[r.C.Ancestor]
		ev.Category, ev.Reason = propose(ev, announced)
		rep.Top = append(rep.Top, ev)
	}

	// The served file, then the reports.
	bucket := o.bucket
	if bucket == "" {
		bucket = envFileValue(".env.gcp", "BUCKET")
	}
	doc := servedConflicts{Dataset: "current", Generation: ix.Gen, Revision: o.rev, Ranking: "v2.3", RankingCommit: rankingV23Commit,
		From: o.from.Format(time.RFC3339), To: o.to.Format(time.RFC3339), NRanked: len(ranked)}
	for n, r := range ranked[:min(o.listN, len(ranked))] {
		i := idx[r.C]
		it := servedItem{Rank: r.Rank, Child: inputs[i].Child.String(), ChildOrigins: setASNs(ix, r.C.ChildSet),
			Ancestor: ix.Prefix(uint32(r.C.Ancestor)).String(), AncestorOrigins: inputs[i].Anc, //nolint:gosec // ids >= 0
			Start: unixRFC(r.C.Start), End: unixRFC(r.C.End), PeersSeen: r.C.PeersSeen, Addresses: r.C.Addresses,
			Novel: r.F.Novel, Spread60: r.F.Spread[detect.Spread60], Unrelated: !r.F.Linked[detect.Spread60] && !r.F.Outside}
		if n < len(rep.Top) {
			it.Evidence = map[string]any{"proposed_category": rep.Top[n].Category, "proposed_reason": rep.Top[n].Reason,
				"duration_s": rep.Top[n].DurationS, "new_origin_prefixes_in_window": rep.Top[n].OriginPrefixes,
				"ancestor_origin_also_announces_child_at_other_times": rep.Top[n].AncAlsoOther, "status": "proposed",
				"new_origin_short_conflict_covers": rep.Top[n].SerialCovers, "cover_unrelated_new_origins": rep.Top[n].CoverFanout,
				"heuristic": rep.Heuristic}
		}
		doc.Items = append(doc.Items, it)
	}
	dst, err := conflictsDest{st: st, bucket: bucket, upload: o.upload}.write(ctx, o.storeDir, doc)
	if err != nil {
		return err
	}
	rep.Objects = dst

	rawDir := filepath.Join(o.out, "raw", "detector")
	if err := os.MkdirAll(rawDir, 0o755); err != nil { //nolint:gosec // results are public
		return fmt.Errorf("triage: %w", err)
	}
	jb, err := json.MarshalIndent(rep, "", " ")
	if err != nil {
		return fmt.Errorf("triage: %w", err)
	}
	rawFile := filepath.Join(rawDir, fmt.Sprintf("triage-%dd-local.json", o.days))
	if o.rev > 0 {
		rawFile = filepath.Join(rawDir, fmt.Sprintf("triage-%dd-r%d-local.json", o.days, o.rev))
	}
	if err := os.WriteFile(rawFile, append(jb, '\n'), 0o644); err != nil { //nolint:gosec // results are public
		return fmt.Errorf("triage: %w", err)
	}
	mdFile := filepath.Join(o.out, "detector.md")
	if err := replaceMDSection(mdFile, triageHeading, renderTriage(rep, rawFile)); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "triage: generation %d, N = %d conflicts, %d began in window, %d novel, %d unrelated at 60 s\nwrote %s, %s; objects: %s\n",
		rep.Gen, rep.N, rep.NInWindow, rep.NNovel, rep.NUnrelated, rawFile, mdFile, strings.Join(dst, ", "))
	return err
}

// originPrefixCounts counts, per target AS, the prefixes of ix that have an
// event whose set contains it.
func originPrefixCounts(ix *index.Index, targets map[uint32]bool) map[uint32]int {
	out := map[uint32]int{}
	for id := range ix.Prefixes {
		seen := map[uint32]bool{}
		for k := ix.Off[id]; k < ix.Off[id+1]; k++ {
			s := ix.Ev[k].Set
			for _, a := range ix.ASNs[ix.SetOff[s]:ix.SetOff[s+1]] {
				if targets[a] && !seen[a] {
					seen[a] = true
					out[a]++
				}
			}
		}
	}
	return out
}

// ancestorOtherSeconds is how long, outside the conflict's own interval, the
// child prefix's origin set contains an origin of the ancestor.
func ancestorOtherSeconds(ix *index.Index, c detect.Conflict, anc []uint32) int64 {
	var total int64
	lo, hi := ix.Off[c.Child], ix.Off[c.Child+1]
	for k := lo; k < hi; k++ {
		from := ix.Base + int64(ix.Ev[k].T)
		to := ix.End
		if k+1 < hi {
			to = ix.Base + int64(ix.Ev[k+1].T)
		}
		s := ix.Ev[k].Set
		if !slices.ContainsFunc(ix.ASNs[ix.SetOff[s]:ix.SetOff[s+1]], func(a uint32) bool { return slices.Contains(anc, a) }) {
			continue
		}
		// Remove the overlap with [c.Start, c.End).
		from2, to2 := max(from, c.Start), min(to, c.End)
		overlap := max(to2-from2, 0)
		total += (to - from) - overlap
	}
	return total
}

// Triage thresholds (propose v2). Registered in their own commit before the
// 28-day triage was re-run with them, as the rankings are; the v1 top-20
// table had been seen when they were written. The top of v2.3 is by
// construction novel and unrelated by paths and CAIDA, so v1, which branched
// on those same keys, could only answer "possible leak or hijack" there. v2
// adds evidence the ranking does not use: how long the conflict lasts, how
// many unrelated covers the new origin's short conflicts sit under, and how
// many unrelated new origins announce pieces of the same cover.
const (
	// triageTransientS: a conflict shorter than this is a transient.
	triageTransientS = 120
	// triageShortS and triageSerialCovers: an origin whose short conflicts
	// sit under at least triageSerialCovers distinct covering origin sets
	// announces other networks' space for short spells, as a DDoS
	// mitigation or scrubbing service does.
	triageShortS       = 24 * 3600
	triageSerialCovers = 3
	// triageLeaseS and triageLeaseFanout: a conflict lasting at least
	// triageLeaseS under a cover that at least triageLeaseFanout unrelated
	// new origins announce pieces of looks like sub-allocated or leased
	// space announced by its users.
	triageLeaseS      = 7 * 24 * 3600
	triageLeaseFanout = 3
)

// triageSignals computes, over every conflict that began in the window
// (in, with its features f and new origins newOf), SerialCovers per new
// origin and CoverFanout per covering prefix id.
func triageSignals(in []detect.Conflict, f []detect.V2, newOf [][]uint32) (serial map[uint32]int, fanout map[int32]int) {
	covers := map[uint32]map[uint32]bool{} // origin -> covering origin sets of its short conflicts
	origins := map[int32]map[uint32]bool{} // cover prefix -> unrelated new origins
	for i, c := range in {
		unrelated := !f[i].Linked[detect.Spread60] && !f[i].Outside
		for _, a := range newOf[i] {
			if c.End-c.Start < triageShortS {
				if covers[a] == nil {
					covers[a] = map[uint32]bool{}
				}
				covers[a][c.AncSet] = true
			}
			if unrelated {
				if origins[c.Ancestor] == nil {
					origins[c.Ancestor] = map[uint32]bool{}
				}
				origins[c.Ancestor][a] = true
			}
		}
	}
	serial, fanout = map[uint32]int{}, map[int32]int{}
	for a, s := range covers {
		serial[a] = len(s)
	}
	for p, s := range origins {
		fanout[p] = len(s)
	}
	return serial, fanout
}

// propose gives a proposed category and a one-line reason from the evidence
// (propose v2, thresholds above). It is a heuristic for a human to confirm,
// not a finding.
func propose(e evidence, announced map[uint32]int) (cat, reason string) {
	most := 0
	for _, a := range e.NewOrigins {
		most = max(most, announced[a])
	}
	shared := false
	for _, a := range e.ChildOrigins {
		if slices.Contains(e.AncOrigins, a) {
			shared = true
		}
	}
	switch {
	case e.CAIDARelated:
		return "customer more-specific", "CAIDA relates the new origin " + asList(e.NewOrigins) + " to the covering origin " + asList(e.AncOrigins) + " (provider-customer or same organisation)"
	case e.Linked:
		return "customer more-specific", "a peer's route to one origin passes through the other's AS within 60 s of the start, as a customer route would"
	case shared:
		return "MOAS", "the child is announced by the covering origin " + asList(e.AncOrigins) + " and by " + asList(e.NewOrigins) + " together"
	case e.DurationS < triageTransientS:
		return "transient (unknown)", fmt.Sprintf("lasted %d s, under %d s: too short to tell a mistake, a flap or an attack apart", e.DurationS, triageTransientS)
	case e.AncAlsoOther && most >= 10:
		return "anycast or scrubbing", fmt.Sprintf("the covering origin announces the child at other times (%d s) and %s announces %d prefixes in the window: an origin toggling a protected or anycast prefix", e.AncOtherSecs, asList(e.NewOrigins), most)
	case e.AncAlsoOther:
		return "MOAS", fmt.Sprintf("the covering origin also announces the child at other times (%d s) and an unrelated origin %s takes turns with it", e.AncOtherSecs, asList(e.NewOrigins))
	case e.SerialCovers >= triageSerialCovers && e.DurationS < triageShortS:
		return "DDoS scrubbing or mitigation", fmt.Sprintf("%s announced short more-specifics under %d distinct covering origin sets in the window and this one lasted %s: a pattern of a mitigation service announcing customers' space", asList(e.NewOrigins), e.SerialCovers, time.Duration(e.DurationS)*time.Second)
	case e.CoverFanout >= triageLeaseFanout && e.DurationS >= triageLeaseS:
		return "sub-allocated or leased space", fmt.Sprintf("%d unrelated origins announce pieces of %s in the window and this one lasted %s: space the holder lets others announce, without a BGP relationship", e.CoverFanout, e.Ancestor, time.Duration(e.DurationS)*time.Second)
	case e.Novel:
		return "possible leak or hijack", fmt.Sprintf("%s never announced this prefix under the cover in the 3 days before the window, has no path or CAIDA relation to %s, and announces %d prefixes in the window", asList(e.NewOrigins), asList(e.AncOrigins), most)
	}
	return "unknown", "unrelated to the covering origin by paths and CAIDA, but the pair was seen under the cover before the window"
}

// replaceMDSection replaces the "## <heading>" section of the markdown file at
// path (up to the next "## " heading) or appends it.
func replaceMDSection(file, heading, body string) error {
	b, err := os.ReadFile(file) //nolint:gosec // results file
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("triage: %w", err)
	}
	text := string(b)
	marker := "## " + heading + "\n"
	if i := strings.Index(text, marker); i >= 0 {
		rest := text[i+len(marker):]
		end := len(text)
		if j := strings.Index(rest, "\n## "); j >= 0 {
			end = i + len(marker) + j + 1
		}
		text = text[:i] + text[end:]
	}
	text = strings.TrimRight(text, "\n") + "\n\n" + body
	if err := os.WriteFile(file, []byte(text), 0o644); err != nil { //nolint:gosec // results are public
		return fmt.Errorf("triage: %w", err)
	}
	return nil
}

func renderTriage(rep *triageReport, raw string) string {
	var w strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&w, format, a...) }
	p("## %s\n\n", triageHeading)
	p("local · %s · window %s · prod generation %d · %d peers. Generated by `go run ./cmd/rrtool triage -size 28d` (%s) at %s on HEAD `%s`. Raw: `%s`.\n\n",
		rep.CPU, rep.Window, rep.Gen, rep.Peers, rep.GoVersion, rep.GeneratedAt, short(rep.HEAD), filepath.ToSlash(raw))
	p("Ranking: %s. N = %d conflicts in the window, %d began inside it and are ranked; %d of those are novel (the (prefix, origin) pair was not announced under the cover in the %d days before the window) and %d are unrelated by paths and CAIDA at 60 s, %d both. Inputs: %d files checked against `data/lock.json`; novelty history from `%s` (%d files, %d pairs); CAIDA `%s` and `%s`.\n\n",
		rep.Ranking, rep.N, rep.NInWindow, rep.NNovel, rep.History.Days, rep.NUnrelated, rep.NUnrelatedNovel, rep.InputFiles, rep.History.Dump, rep.History.Files, rep.History.Pairs, rep.CAIDA.ASRel, rep.CAIDA.AS2Org)
	if rep.TopTie > 1 {
		p("**The top of this ranking is a tie.** The first %d ranked conflicts are equal on every v2.3 key: unrelated, novel, and Spread60 = %d of %d selected peers (the most possible). Inside a tie v2.3 orders by start time, so the top %d below are the %d earliest of these %d (their starts run from %s to %s over the whole tie). Their order says when they began, not which is more suspicious.\n\n",
			rep.TopTie, rep.TopTieSpread, rep.Peers, min(len(rep.Top), rep.TopTie), min(len(rep.Top), rep.TopTie), rep.TopTie, strings.Replace(rep.TopTieFirst, "T", " ", 1), strings.Replace(rep.TopTieLast, "T", " ", 1))
	}
	p("Categories: %s. Its thresholds were committed before this run: a conflict under %d s is transient; an origin whose conflicts shorter than %d h sit under at least %d distinct covering origin sets is a likely scrubbing or mitigation service (for its conflicts under %d h); a conflict lasting at least %d days under a cover that at least %d unrelated origins announce pieces of is likely sub-allocated or leased space; other novel, unrelated conflicts stay \"possible leak or hijack\".\n\n",
		rep.Heuristic, triageTransientS, triageShortS/3600, triageSerialCovers, triageShortS/3600, triageLeaseS/86400, triageLeaseFanout)
	p("Evidence columns are measured on the index, except Spread60 (selected peers whose route to the child had a new origin within 60 s of the start, from the replay). **Every category below is a proposal** (a heuristic in `propose`, cmd/rrtool/triage.go), written for a person to confirm; none was checked against an outside source. \"Existed at window start\" is no for every row by construction: only conflicts that began after the window start are ranked. \"peers seen\" is the index's count at the conflict's start only; Spread60 counts the peers that carried the new origin within 60 s.\n\n")
	p("| rank | child | child origins | covering prefix (origins) | start (UTC) | duration | peers seen (at start) | Spread60 | existed at start | prefixes the new origin announces | cover's origin also announces child at other times | covers of the new origin's short conflicts | unrelated new origins under this cover | proposed category (proposed) |\n| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	for _, e := range rep.Top {
		var pf []string
		for _, a := range e.NewOrigins {
			pf = append(pf, fmt.Sprintf("AS%d: %d", a, e.OriginPrefixes[fmt.Sprintf("AS%d", a)]))
		}
		other := "no"
		if e.AncAlsoOther {
			other = fmt.Sprintf("yes (%d s)", e.AncOtherSecs)
		}
		p("| %d | %s | %s | %s (%s) | %s | %s | %d | %d of %d | no | %s | %s | %d | %d | **%s** (proposed): %s |\n", e.Rank, e.Child, asList(e.ChildOrigins), e.Ancestor, asList(e.AncOrigins),
			strings.Replace(e.Start, "T", " ", 1), time.Duration(e.DurationS)*time.Second, e.PeersSeen, e.Spread60, rep.Peers, strings.Join(pf, ", "), other, e.SerialCovers, e.CoverFanout, e.Category, e.Reason)
	}
	p("\nReplay notes: %s. Spread is computed from the window's first table dump and the update files (later dumps are not applied), so over 28 days a peer's table can drift from the real one; the same limitation as `rank2` with a longer window.\n\n", strings.Join(rep.Replay, "; "))
	kept := ""
	if rep.Revision > 0 {
		kept = fmt.Sprintf(" (revision %d, a new object; the earlier gen-%d.json and the earlier raw file are kept unchanged)", rep.Revision, rep.Gen)
	}
	p("Served file: %s%s. It holds the top of the ranking, with this evidence on the first %d rows, every category marked \"proposed\".\n", strings.Join(rep.Objects, ", "), kept, len(rep.Top))
	p("\nNot done yet: Spread is replayed from the window's first table dump and update files only; measuring how far that replay drifts from each later dump (it would not change the frozen ranking) is future work, as is a human check of each row against whois, IRR and PeeringDB.\n")
	return w.String()
}
