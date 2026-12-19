package main

// rrtool rank2: ranking v2 (internal/detect/ranking_v2.go, DRAFT) on one
// incident or ordinary day of results/raw/detector/v2-incidents.json.
//
//	rrtool rank2 -id 2008-youtube
//	rrtool rank2 -id day-2026-11-10
//
//  1. Inputs are checked against the lock; the index is built (or reused)
//     with ingest.Full like rrtool detect, IPv4 only.
//  2. Detect runs over the window. For the conflicts that began inside it,
//     Novel comes from the index; Spread from a replay of the window's first
//     table dump and its update files (same files and same R11 alignment as
//     ingest) for the selected peers.
//     Novel also looks back -history-days (3) before the window; v2.3's
//     CAIDA relations come from -asrel and -as2org (each may be absent).
//  3. Only then the scoring conflicts (incidents): DDR-14 (new origins
//     contain the hijacker, child in v2-victims.json's victim space), plus
//     the committed row rule for comparison.
//  4. Writes results/raw/detector/v2-<id>[-<tag>]-local.json and prints a
//     summary.
//
// Held-out incidents are refused unless -allow-heldout (Stage B).

import (
	"cmp"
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

	"golang.org/x/sync/errgroup"

	"github.com/nirmalraj142007-byte/routerewind/internal/detect"
	"github.com/nirmalraj142007-byte/routerewind/internal/fetch"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/ingest"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

type v2Incident struct {
	ID        string `json:"id"`
	Split     string `json:"split"`
	Origin    uint32 `json:"origin"`
	VictimNet string `json:"victim_net"`
	SpanFrom  string `json:"span_from"`
	SpanTo    string `json:"span_to"`
	From      string `json:"from"`
	To        string `json:"to"`
	PeersFile string `json:"peers_file"`
}

type v2Spec struct {
	Incidents []v2Incident `json:"incidents"`
	Days      []v2Incident `json:"ordinary_days"`
}

type rank2Opts struct {
	id, specPath, root, collector, storeDir, lockPath, out, dataset, peersPath, tag string
	asrel, as2org, victimsPath                                                      string
	from, to                                                                        time.Time
	top, historyDays                                                                int
	log                                                                             *slog.Logger // replay progress; may be nil
	allowHeldout                                                                    bool
	// -conflicts: also write the v2.3 (60 s) ranking of the conflicts that
	// began in the window as conflicts/<name>/gen-<n>.json for the server.
	conflictsName, bucket string
	conflictsGen          uint64
	conflictsRev          uint64
	upload                bool
}

type v2Row struct {
	RankV23      [3]int   `json:"rank_v23_30_60_120"`
	RankV22      [3]int   `json:"rank_v22_30_60_120"`
	RankV21      [3]int   `json:"rank_v21_30_60_120"`
	RankV20      [3]int   `json:"rank_v20_30_60_120"`
	RankDDR13    int      `json:"rank_ddr13"`
	Child        string   `json:"child"`
	ChildOrigins []uint32 `json:"child_origins"`
	Ancestor     string   `json:"ancestor"`
	AncOrigins   []uint32 `json:"ancestor_origins"`
	NewOrigins   []uint32 `json:"new_origins"`
	Start        string   `json:"start"`
	DurationS    int64    `json:"duration_s"`
	PeersSeen    uint8    `json:"peers_seen_ddr13"`
	AtStart      uint8    `json:"peers_at_start"`
	Spread       [3]uint8 `json:"spread_30_60_120"`
	Novel        bool     `json:"novel"`
	Related      [3]bool  `json:"related_30_60_120"`
	Linked       [3]bool  `json:"linked_30_60_120"`
	Outside      bool     `json:"caida_related"`
	Addresses    uint64   `json:"addresses"`
	Scores       bool     `json:"ddr14_scores,omitempty"`
	Hijack       bool     `json:"hijack_row_rule,omitempty"`
}

// ddr14Score: the ranks of the conflicts that score for an incident under
// DDR-14 (new origins contain the hijacker; child in the victim space).
type ddr14Score struct {
	N      int        `json:"n_scoring_conflicts"`
	Best   [3]int     `json:"best_30_60_120"`
	Median [3]float64 `json:"median_30_60_120"`
	Top50  [3]int     `json:"in_top50_30_60_120"`
}

func scoreRanks(rs [][3]int) ddr14Score {
	sc := ddr14Score{N: len(rs)}
	for w := range 3 {
		var xs []int
		for _, r := range rs {
			xs = append(xs, r[w])
			if r[w] <= 50 {
				sc.Top50[w]++
			}
		}
		if len(xs) == 0 {
			continue
		}
		slices.Sort(xs)
		sc.Best[w] = xs[0]
		if m := len(xs) / 2; len(xs)%2 == 1 {
			sc.Median[w] = float64(xs[m])
		} else {
			sc.Median[w] = float64(xs[m-1]+xs[m]) / 2
		}
	}
	return sc
}

type v2Report struct {
	Where       string      `json:"where"`
	CPU         string      `json:"cpu"`
	GoVersion   string      `json:"go_version"`
	GeneratedAt string      `json:"generated_at"`
	Ranking     string      `json:"ranking"`
	HEAD        string      `json:"head"`
	ID          string      `json:"id"`
	Split       string      `json:"split"`
	From        string      `json:"from"`
	To          string      `json:"to"`
	PeersFile   string      `json:"peers_file"`
	Peers       int         `json:"peers"`
	InputFiles  int         `json:"input_files_verified"`
	Gen         uint64      `json:"gen"`
	Prefixes    int         `json:"prefixes"`
	Events      int         `json:"events"`
	Replay      []string    `json:"replay_notes"`
	History     historyInfo `json:"novel_history"`
	CAIDA       caidaInfo   `json:"caida"`

	N         int `json:"n_conflicts"`
	NInWindow int `json:"n_began_in_window"`
	NNovel    int `json:"n_novel_in_window"`
	// Unrelated at 60 s under each version (v2.1 Related, v2.2 Linked,
	// v2.3 Linked or CAIDA); NOutside: related by CAIDA; NUnrelatedNovel:
	// unrelated under v2.3 and novel.
	NUnrelated21    int `json:"n_unrelated60_v21"`
	NUnrelated22    int `json:"n_unrelated60_v22"`
	NUnrelated23    int `json:"n_unrelated60_v23"`
	NOutside        int `json:"n_caida_related"`
	NUnrelatedNovel int `json:"n_unrelated60_v23_novel"`
	// Replay check over the conflicts that start with a change of the
	// child's own set: AtStartZero have no peer carrying a new origin at the
	// end of Start (should be 0); AtStartAbove have more than PeersSeen
	// (allowed: announcements later in the same second).
	AtStartChecked int `json:"n_checked_peers_at_start"`
	AtStartZero    int `json:"n_peers_at_start_zero"`
	AtStartAbove   int `json:"n_peers_at_start_above_peers_seen"`
	// Spread60Hist[k]: in-window conflicts with Spread60 = k; NovelHist the
	// same for the novel ones; UnrelNovelHist for the v2.3-unrelated novel.
	Spread60Hist   []int `json:"spread60_hist"`
	NovelHist      []int `json:"novel_spread60_hist"`
	UnrelNovelHist []int `json:"unrelated60_v23_novel_spread60_hist"`

	// Incidents only.
	Origin        uint32                `json:"hijack_origin,omitempty"`
	SeenBy        []string              `json:"peers_announcing_hijack_origin,omitempty"`
	SeenInSpanNew []string              `json:"peers_announcing_origin_in_span_for_new_prefixes,omitempty"`
	Excluded      bool                  `json:"excluded"`
	VictimPfx     int                   `json:"ddr14_victim_prefixes"`
	DDR14         map[string]ddr14Score `json:"ddr14"`
	Pass          bool                  `json:"ddr14_pass_v23_60s_top10"`
	RowRule       map[string][3]int     `json:"best_rank_committed_row_rule"`
	Scoring       []v2Row               `json:"ddr14_scoring_top"`

	Top []v2Row `json:"top_60s"`
}

func parseRank2Flags(args []string) (rank2Opts, v2Incident, error) {
	var o rank2Opts
	fs := flag.NewFlagSet("rank2", flag.ContinueOnError)
	fs.StringVar(&o.id, "id", "", "incident id, or day-YYYY-MM-DD for an ordinary day (required)")
	fs.StringVar(&o.specPath, "incidents", "results/raw/detector/v2-incidents.json", "committed incidents, split and ordinary days")
	fs.StringVar(&o.root, "root", "data/raw", "raw data root")
	fs.StringVar(&o.collector, "collector", "route-views2", "RouteViews collector")
	fs.StringVar(&o.storeDir, "store", "data/store", "directory store for the generation")
	fs.StringVar(&o.lockPath, "lock", "data/lock.json", "lock file")
	fs.StringVar(&o.out, "out", "results/raw/detector", "where v2-<id>-local.json goes")
	fs.StringVar(&o.dataset, "dataset", "", "store dataset (default v2-<id>)")
	fs.StringVar(&o.peersPath, "peers", "", "peers file (default: the spec's, else data/peers-<id>.json)")
	fs.IntVar(&o.top, "top", 20, "rows listed")
	fs.StringVar(&o.tag, "tag", "", "iteration tag: the report goes to v2-<id>-<tag>-local.json")
	fs.BoolVar(&o.allowHeldout, "allow-heldout", false, "allow a held-out incident (Stage B only)")
	fs.IntVar(&o.historyDays, "history-days", 3, "Novel lookback before the window, in days (DDR-14: 3 for every window; 0 = none)")
	fs.StringVar(&o.asrel, "asrel", "", "CAIDA serial-1 as-rel file under <root>/caida (\"\" = absent)")
	fs.StringVar(&o.as2org, "as2org", "", "CAIDA as-org2info file under <root>/caida (\"\" = absent)")
	fs.StringVar(&o.conflictsName, "conflicts", "", "write conflicts/<name>/gen-<n>.json (v2.3 order) for the server, e.g. incident-2018 (default: none)")
	fs.Uint64Var(&o.conflictsGen, "conflicts-gen", 0, "index generation of the served dataset the file belongs to, e.g. 1 for incident-2018 (required with -conflicts)")
	fs.Uint64Var(&o.conflictsRev, "conflicts-rev", 0, "revision of the conflicts file: a new object gen-<n>.r<rev>.json; 0 writes gen-<n>.json")
	fs.StringVar(&o.bucket, "bucket", os.Getenv("RR_BUCKET"), "bucket for the conflicts file (default $RR_BUCKET, else BUCKET in .env.gcp)")
	fs.BoolVar(&o.upload, "upload", false, "with -conflicts: upload the file to the bucket")
	fs.StringVar(&o.victimsPath, "victims", "results/raw/detector/v2-victims.json", "DDR-14 victim space")
	fromOver := fs.String("from", "", "override the spec's window start (RFC 3339), e.g. when the archive's first dump is not on the even hour")
	toOver := fs.String("to", "", "override the spec's window end (RFC 3339)")
	if err := fs.Parse(args); err != nil {
		return o, v2Incident{}, err
	}
	if fs.NArg() > 0 || o.id == "" {
		return o, v2Incident{}, errors.New("rank2: -id is required and there are no arguments")
	}
	b, err := os.ReadFile(o.specPath)
	if err != nil {
		return o, v2Incident{}, fmt.Errorf("rank2: %w", err)
	}
	var spec v2Spec
	if err := json.Unmarshal(b, &spec); err != nil {
		return o, v2Incident{}, fmt.Errorf("rank2: %s: %w", o.specPath, err)
	}
	var inc v2Incident
	found := false
	for _, x := range spec.Incidents {
		if x.ID == o.id {
			inc, found = x, true
		}
	}
	for _, d := range spec.Days {
		if "day-"+d.From[:10] == o.id {
			inc, found = d, true
			inc.ID, inc.Split = o.id, "ordinary"
		}
	}
	if !found {
		return o, inc, fmt.Errorf("rank2: %q is not in %s", o.id, o.specPath)
	}
	if o.conflictsName != "" && o.conflictsGen == 0 {
		return o, inc, errors.New("rank2: -conflicts needs -conflicts-gen")
	}
	if inc.Split == "held-out" && !o.allowHeldout {
		return o, inc, fmt.Errorf("rank2: %s is held out: Stage A does not open its data", o.id)
	}
	if *fromOver != "" {
		inc.From = *fromOver
	}
	if *toOver != "" {
		inc.To = *toOver
	}
	if o.from, err = time.Parse(time.RFC3339, inc.From); err != nil {
		return o, inc, fmt.Errorf("rank2: from: %w", err)
	}
	if o.to, err = time.Parse(time.RFC3339, inc.To); err != nil {
		return o, inc, fmt.Errorf("rank2: to: %w", err)
	}
	if o.dataset == "" {
		o.dataset = "v2-" + o.id
	}
	if o.peersPath == "" {
		o.peersPath = inc.PeersFile
	}
	if o.peersPath == "" {
		o.peersPath = "data/peers-" + o.id + ".json"
	}
	return o, inc, nil
}

func runRank2(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	o, inc, err := parseRank2Flags(args)
	if err != nil {
		return err
	}
	peers, err := loadPeers(o.peersPath)
	if err != nil {
		return err
	}
	_, _, head, _ := provenance(ctx)
	rep := &v2Report{
		Where: "local", CPU: cpuModel(), GoVersion: runtime.Version(), GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Ranking: "v2.3 DRAFT (internal/detect/ranking_v2.go, uncommitted); v2.2, v2.1, v2.0 and DDR-13 ranks alongside", HEAD: head.Hash,
		ID: o.id, Split: inc.Split, From: inc.From, To: inc.To, PeersFile: o.peersPath, Peers: len(peers),
	}

	// 1. Inputs and index.
	dOpts := detectOpts{dataset: o.dataset, root: o.root, collector: o.collector, peersPath: o.peersPath,
		storeDir: o.storeDir, lockPath: o.lockPath, from: o.from, to: o.to}
	src := ingest.DirSource{Root: o.root, Collector: o.collector}
	files, err := verifyInputs(ctx, src, dOpts)
	if err != nil {
		return err
	}
	rep.InputFiles = len(files)
	lock, err := fetch.ReadLock(o.lockPath)
	if err != nil {
		return fmt.Errorf("rank2: %w", err)
	}
	sums := lock.Checksums()
	var hist *detect.History
	if o.historyDays > 0 {
		if hist, rep.History, err = readHistory(ctx, src, sums, o.root, o.collector, o.from, o.historyDays, peers); err != nil {
			return err
		}
		log.Info("rank2: history", "files", rep.History.Files, "pairs", rep.History.Pairs)
	}
	rel, cinfo, err := loadRelations(ctx, sums, o.root, o.asrel, o.as2org)
	if err != nil {
		return err
	}
	rep.CAIDA = cinfo
	var victims *victimSpace
	if inc.Origin != 0 {
		if victims, err = loadVictims(o.victimsPath, o.id); err != nil {
			return err
		}
	}
	st, err := store.NewDir(o.storeDir)
	if err != nil {
		return err
	}
	ix, ref, _, err := incidentIndex(ctx, st, src, dOpts, peers, log)
	if err != nil {
		return err
	}
	if ix, _, err = ipv4Only(ix); err != nil {
		return err
	}
	rep.Gen, rep.Prefixes, rep.Events = ref.Gen, len(ix.Prefixes), len(ix.Ev)
	log.Info("rank2: index", "gen", ix.Gen, "P", rep.Prefixes, "E", rep.Events)

	// 2. Detect, signals, ranks.
	cs, _, err := detect.Detect(ctx, ix, o.from.Unix(), o.to.Unix(), detect.Options{})
	if err != nil {
		return fmt.Errorf("rank2: %w", err)
	}
	ws := o.from.Unix()
	var in []detect.Conflict
	for _, c := range cs {
		if c.Start > ws {
			in = append(in, c)
		}
	}
	rep.N, rep.NInWindow = len(cs), len(in)
	novel := detect.Novel(ix, in, hist)
	inputs := make([]detect.SpreadInput, len(in))
	for i, c := range in {
		inputs[i] = detect.SpreadInput{Child: ix.Prefix(uint32(c.Child)), Start: c.Start, New: detect.NewOrigins(ix, c), Anc: setASNs(ix, c.AncSet)} //nolint:gosec // ids >= 0
	}
	tr := detect.NewSpreadTracker(inputs, len(peers))
	onRIB := func(netip.Prefix, uint32) {}
	if victims != nil {
		onRIB = func(p netip.Prefix, origin uint32) {
			if victims.asns[origin] {
				victims.pfx[p.Masked()] = true
			}
		}
	}
	seen, err := replay(ctx, src, o, peers, tr, inc, rep, onRIB)
	if err != nil {
		return err
	}
	spread, atStart := tr.Result(), tr.AtStart()
	feats := make([]detect.V2, len(in))
	rep.Spread60Hist, rep.NovelHist, rep.UnrelNovelHist = make([]int, len(peers)+1), make([]int, len(peers)+1), make([]int, len(peers)+1)
	for i := range in {
		f := detect.V2{Novel: novel[i], Spread: spread[i].Spread, Related: spread[i].Related, Linked: spread[i].Linked,
			Outside: rel.RelatedAny(inputs[i].New, inputs[i].Anc)}
		feats[i] = f
		s := min(int(f.Spread[detect.Spread60]), len(peers))
		rep.Spread60Hist[s]++
		if f.Novel {
			rep.NNovel++
			rep.NovelHist[s]++
		}
		if f.Outside {
			rep.NOutside++
		}
		if !f.Related[detect.Spread60] {
			rep.NUnrelated21++
		}
		if !f.Linked[detect.Spread60] {
			rep.NUnrelated22++
		}
		if !f.Linked[detect.Spread60] && !f.Outside {
			rep.NUnrelated23++
			if f.Novel {
				rep.NUnrelatedNovel++
				rep.UnrelNovelHist[s]++
			}
		}
		// Replay check: a conflict that starts with a change of the child's
		// own set to one with a new origin has at least one peer carrying it
		// at the end of that second. (PeersSeen is not a bound: it is taken
		// at the first announcement that changed the set, and more peers can
		// follow within the same second.)
		if childChangedAt(ix, in[i].Child, in[i].Start) {
			rep.AtStartChecked++
			if atStart[i] == 0 {
				rep.AtStartZero++
			}
			if atStart[i] > in[i].PeersSeen {
				rep.AtStartAbove++
			}
		}
	}
	type key struct {
		child, anc int32
		start      int64
		cs         uint32
	}
	k := func(c detect.Conflict) key { return key{c.Child, c.Ancestor, c.Start, c.ChildSet} }
	// v2.3 (current), then v2.2, v2.1 and v2.0 (earlier iterations, for the
	// design log). ranks[v][key][w].
	names := []string{"v2.3", "v2.2", "v2.1", "v2.0"}
	versions := []func([]detect.Conflict, []detect.V2, int64, int) []detect.RankedV2{detect.RankV2, detect.RankV22, detect.RankV21, detect.RankV20}
	ranks := make([]map[key]*[3]int, len(versions))
	var primary []detect.RankedV2
	for v, rank := range versions {
		ranks[v] = map[key]*[3]int{}
		for w := range 3 {
			r := rank(in, feats, ws, w)
			for _, x := range r {
				if ranks[v][k(x.C)] == nil {
					ranks[v][k(x.C)] = new([3]int)
				}
				ranks[v][k(x.C)][w] = x.Rank
			}
			if v == 0 && w == detect.Spread60 {
				primary = r
			}
		}
	}
	ddr := map[key]int{}
	for _, r := range detect.RankDDR13(cs, ws) {
		ddr[k(r.C)] = r.Rank
	}
	idx := map[key]int{}
	for i, c := range in {
		idx[k(c)] = i
	}

	var objects []string
	if o.conflictsName != "" {
		doc := servedConflicts{Dataset: o.conflictsName, Generation: o.conflictsGen, Revision: o.conflictsRev, Ranking: "v2.3", RankingCommit: rankingV23Commit,
			From: inc.From, To: inc.To, NRanked: len(in)}
		for _, r := range primary {
			doc.Items = append(doc.Items, servedItem{
				Rank: r.Rank, Child: ix.Prefix(uint32(r.C.Child)).String(), ChildOrigins: setASNs(ix, r.C.ChildSet), //nolint:gosec // ids >= 0
				Ancestor: ix.Prefix(uint32(r.C.Ancestor)).String(), AncestorOrigins: setASNs(ix, r.C.AncSet), //nolint:gosec // ids >= 0
				Start: unixRFC(r.C.Start), End: unixRFC(r.C.End), PeersSeen: r.C.PeersSeen, Addresses: r.C.Addresses,
				Novel: r.F.Novel, Spread60: r.F.Spread[detect.Spread60], Unrelated: !r.F.Linked[detect.Spread60] && !r.F.Outside,
			})
		}
		dst, err := writeConflicts(ctx, o, doc)
		if err != nil {
			return err
		}
		objects = dst
	}

	// 3. Only now: the scoring conflicts (DDR-14) and the committed row rule.
	var victim netip.Prefix
	if inc.VictimNet != "" {
		if victim, err = netip.ParsePrefix(inc.VictimNet); err != nil {
			return fmt.Errorf("rank2: victim_net: %w", err)
		}
	}
	spanFrom, spanTo := int64(0), int64(1<<62)
	if inc.SpanFrom != "" {
		a, err1 := time.Parse(time.RFC3339, inc.SpanFrom)
		b, err2 := time.Parse(time.RFC3339, inc.SpanTo)
		if err := errors.Join(err1, err2); err != nil {
			return fmt.Errorf("rank2: span: %w", err)
		}
		spanFrom, spanTo = a.Unix(), b.Unix()
	}
	isHijack := func(c detect.Conflict) bool {
		if inc.Origin == 0 {
			return false
		}
		child := ix.Prefix(uint32(c.Child)) //nolint:gosec // ids >= 0
		return slices.Contains(setASNs(ix, c.ChildSet), inc.Origin) && !slices.Contains(setASNs(ix, c.AncSet), inc.Origin) &&
			(!victim.IsValid() || victim.Bits() <= child.Bits() && victim.Contains(child.Addr())) &&
			c.Start >= spanFrom && c.Start <= spanTo
	}
	scores := func(c detect.Conflict) bool {
		return victims != nil && slices.Contains(inputs[idx[k(c)]].New, victims.hijacker) &&
			victims.contains(ix.Prefix(uint32(c.Child))) //nolint:gosec // ids >= 0
	}
	row := func(r detect.RankedV2) v2Row {
		i := idx[k(r.C)]
		c := r.C
		return v2Row{
			RankV23: *ranks[0][k(c)], RankV22: *ranks[1][k(c)], RankV21: *ranks[2][k(c)], RankV20: *ranks[3][k(c)], RankDDR13: ddr[k(c)],
			Child: ix.Prefix(uint32(c.Child)).String(), ChildOrigins: setASNs(ix, c.ChildSet), //nolint:gosec // ids >= 0
			Ancestor: ix.Prefix(uint32(c.Ancestor)).String(), AncOrigins: setASNs(ix, c.AncSet), //nolint:gosec // ids >= 0
			NewOrigins: inputs[i].New, Start: unixRFC(c.Start), DurationS: c.End - c.Start,
			PeersSeen: c.PeersSeen, AtStart: atStart[i], Spread: r.F.Spread, Related: r.F.Related, Linked: r.F.Linked,
			Outside: r.F.Outside, Novel: r.F.Novel, Addresses: c.Addresses, Scores: scores(c), Hijack: isHijack(c),
		}
	}
	for _, r := range primary[:min(o.top, len(primary))] {
		rep.Top = append(rep.Top, row(r))
	}
	if inc.Origin != 0 {
		rep.Origin = inc.Origin
		rep.SeenBy, rep.SeenInSpanNew = seen.all, seen.inSpanNew
		rep.Excluded = len(seen.all) == 0
		rep.VictimPfx = len(victims.pfx)
		byVersion := make([][][3]int, len(versions)+1) // + v1
		rep.RowRule = map[string][3]int{}
		for _, r := range primary {
			if isHijack(r.C) {
				for v, name := range names {
					best, rk := rep.RowRule[name], *ranks[v][k(r.C)]
					for w := range 3 {
						if best[w] == 0 || rk[w] < best[w] {
							best[w] = rk[w]
						}
					}
					rep.RowRule[name] = best
				}
			}
			if !scores(r.C) {
				continue
			}
			for v := range versions {
				byVersion[v] = append(byVersion[v], *ranks[v][k(r.C)])
			}
			d := ddr[k(r.C)]
			byVersion[len(versions)] = append(byVersion[len(versions)], [3]int{d, d, d})
			if len(rep.Scoring) < 10 {
				rep.Scoring = append(rep.Scoring, row(r))
			}
		}
		rep.DDR14 = map[string]ddr14Score{"v1": scoreRanks(byVersion[len(versions)])}
		for v, name := range names {
			rep.DDR14[name] = scoreRanks(byVersion[v])
		}
		b := rep.DDR14["v2.3"].Best[detect.Spread60]
		rep.Pass = b > 0 && b <= passRank
	}

	// 4. Report.
	b, err := json.MarshalIndent(rep, "", " ")
	if err != nil {
		return fmt.Errorf("rank2: %w", err)
	}
	base := "v2-" + o.id
	if o.tag != "" {
		base += "-" + o.tag
	}
	name := filepath.Join(o.out, base+"-local.json")
	if err := os.WriteFile(name, append(b, '\n'), 0o644); err != nil { //nolint:gosec // results are public
		return fmt.Errorf("rank2: %w", err)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "rank2 %s (%s): N %d, in window %d, novel %d (history %d d, %d pairs), CAIDA-related %d, unrelated at 60 s v2.1/v2.2/v2.3 %d/%d/%d, v2.3-unrelated and novel %d; replay check on %d: no peer at start %d\n",
		o.id, inc.Split, rep.N, rep.NInWindow, rep.NNovel, o.historyDays, rep.History.Pairs, rep.NOutside,
		rep.NUnrelated21, rep.NUnrelated22, rep.NUnrelated23, rep.NUnrelatedNovel, rep.AtStartChecked, rep.AtStartZero)
	if inc.Origin != 0 {
		fmt.Fprintf(&sb, "hijack AS%d: seen by %d selected peers; excluded %v; DDR-14 victim prefixes %d\n", inc.Origin, len(seen.all), rep.Excluded, rep.VictimPfx)
		for _, n := range []string{"v1", "v2.2", "v2.3"} {
			sc := rep.DDR14[n]
			fmt.Fprintf(&sb, "  DDR-14 %-4s: %d scoring conflicts; best 30/60/120 s %v; median %v; in top 50 %v\n", n, sc.N, sc.Best, sc.Median, sc.Top50)
		}
		fmt.Fprintf(&sb, "  pass (v2.3, 60 s, best <= 10): %v\n", rep.Pass)
	}
	fmt.Fprintf(&sb, "wrote %s\n", name)
	if len(objects) > 0 {
		fmt.Fprintf(&sb, "conflicts file: %s\n", strings.Join(objects, ", "))
	}
	_, err = io.WriteString(stdout, sb.String())
	return err
}

type hijackSeen struct {
	all       []string // selected peers that announced the hijack origin for a prefix matching the row rule's prefix condition
	inSpanNew []string // ... inside the span, for a prefix the first table dump never had with that origin
}

// replay feeds the tracker the window's first table dump and update files,
// for the selected peers, as ingest reads them (reduce.Window, R11): updates
// from files starting at or after the dump, records in [dump, to). Later
// table dumps are not applied (ingest resyncs with them; noted in the
// report). It also records which selected peers announced the hijack origin,
// and hands every selected IPv4 route of the dump to onRIB.
func replay(ctx context.Context, src ingest.DirSource, o rank2Opts, peers []mrt.PeerKey, tr *detect.SpreadTracker, inc v2Incident, rep *v2Report,
	onRIB func(netip.Prefix, uint32),
) (hijackSeen, error) {
	slot := make(map[mrt.PeerKey]int, len(peers))
	for i, p := range peers {
		slot[p] = i
	}
	files, err := src.Files(ctx, o.from.Add(-time.Nanosecond), o.to)
	if err != nil {
		return hijackSeen{}, fmt.Errorf("rank2: %w", err)
	}
	var victim netip.Prefix
	if inc.VictimNet != "" {
		victim = netip.MustParsePrefix(inc.VictimNet)
	}
	var spanFrom, spanTo int64 = 0, 1 << 62
	if inc.SpanFrom != "" {
		a, _ := time.Parse(time.RFC3339, inc.SpanFrom)
		b, _ := time.Parse(time.RFC3339, inc.SpanTo)
		spanFrom, spanTo = a.Unix(), b.Unix()
	}
	matches := func(p netip.Prefix, origin uint32) bool {
		return inc.Origin != 0 && origin == inc.Origin && p.Addr().Is4() &&
			(!victim.IsValid() || victim.Bits() <= p.Bits() && victim.Contains(p.Addr()))
	}
	seenAll, seenSpan := map[int]bool{}, map[int]bool{}
	ribHad := map[netip.Prefix]bool{} // prefixes the first dump had with the hijack origin

	var dump time.Time
	dumpIdx := -1
	for i, f := range files {
		if f.Kind == ingest.KindRIB && !f.Start.Before(o.from) {
			dump, dumpIdx = f.Start, i
			break
		}
	}
	if dump.IsZero() {
		return hijackSeen{}, fmt.Errorf("rank2: no table dump in [%s, %s)", o.from, o.to)
	}
	note := func(name string, st mrt.Stats) {
		if st.Errors > 0 {
			rep.Replay = append(rep.Replay, fmt.Sprintf("%s: %d records failed to decode", name, st.Errors))
		}
	}

	// The first table dump seeds the tracker.
	{
		f := files[dumpIdx]
		rc, err := src.Open(ctx, f)
		if err != nil {
			return hijackSeen{}, fmt.Errorf("rank2: %w", err)
		}
		st, err := mrt.ReadRIBPaths(ctx, rc, func(e mrt.RIBEntry, path []uint32) error {
			s, ok := slot[e.Peer]
			if !ok || !e.Prefix.Addr().Is4() { // IPv4 only, links included
				return nil
			}
			tr.Seed(s, e.Prefix, e.Origin, path)
			onRIB(e.Prefix, e.Origin)
			if matches(e.Prefix, e.Origin) {
				seenAll[s] = true
				ribHad[e.Prefix] = true
			}
			return nil
		})
		_ = rc.Close() // read-only
		if err != nil {
			return hijackSeen{}, fmt.Errorf("rank2: %s: %w", f.Name, err)
		}
		note(f.Name, st)
	}
	dumps := 1
	var upd []ingest.FileRef
	for _, f := range files {
		switch {
		case f.Start.Before(dump) || !f.Start.Before(o.to):
		case f.Kind == ingest.KindRIB:
			if !f.Start.Equal(dump) {
				dumps++
			}
		default:
			upd = append(upd, f)
		}
	}

	// Update files are decoded ahead in parallel (at most workers files
	// buffered) and fed to the tracker in file order, as ingest reads them.
	type rec struct {
		t        int64
		slot     int
		prefix   netip.Prefix
		origin   uint32
		path     []uint32
		down     bool // a peer session went down; the other fields are unused
		withdraw bool
	}
	type decoded struct {
		recs []rec
		st   mrt.Stats
		err  error
	}
	decode := func(ctx context.Context, f ingest.FileRef) decoded {
		var d decoded
		rc, err := src.Open(ctx, f)
		if err != nil {
			d.err = fmt.Errorf("rank2: %w", err)
			return d
		}
		defer func() { _ = rc.Close() }() // read-only
		d.st, err = mrt.ReadUpdatesPaths(ctx, rc, func(u mrt.Update, path []uint32) error {
			s, ok := slot[u.Peer]
			if !ok || !u.Prefix.Addr().Is4() || int64(u.T) < dump.Unix() || int64(u.T) >= o.to.Unix() {
				return nil
			}
			r := rec{t: int64(u.T), slot: s, prefix: u.Prefix, withdraw: u.Withdraw, path: slices.Clone(path)}
			if !u.Withdraw {
				r.origin = u.Origin
			}
			d.recs = append(d.recs, r)
			return nil
		}, func(sc mrt.StateChange) error {
			if s, ok := slot[sc.Peer]; ok && sc.Old == mrt.StateEstablished && sc.New != mrt.StateEstablished &&
				int64(sc.T) >= dump.Unix() && int64(sc.T) < o.to.Unix() {
				d.recs = append(d.recs, rec{t: int64(sc.T), slot: s, down: true})
			}
			return nil
		})
		if err != nil {
			d.err = fmt.Errorf("rank2: %s: %w", f.Name, err)
		}
		return d
	}
	ahead := max(min(runtime.NumCPU()/2, 8), 1)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	g, gctx := errgroup.WithContext(cctx)
	tokens := make(chan struct{}, ahead)
	out := make([]chan decoded, len(upd))
	for i := range out {
		out[i] = make(chan decoded, 1)
	}
	g.Go(func() error {
		for i, f := range upd {
			select {
			case tokens <- struct{}{}:
			case <-gctx.Done():
				return nil
			}
			g.Go(func() error {
				out[i] <- decode(gctx, f)
				return nil
			})
		}
		return nil
	})
	var feedErr error
feed:
	for i, f := range upd {
		var d decoded
		select {
		case d = <-out[i]:
		case <-gctx.Done():
			break feed
		}
		<-tokens
		if d.err != nil {
			feedErr = d.err
			break
		}
		note(f.Name, d.st)
		for _, r := range d.recs {
			if r.down {
				tr.PeerDown(r.t, r.slot)
				continue
			}
			tr.Observe(r.t, r.slot, r.prefix, r.origin, r.path)
			if matches(r.prefix, r.origin) {
				seenAll[r.slot] = true
				if r.t >= spanFrom && r.t <= spanTo && !ribHad[r.prefix] {
					seenSpan[r.slot] = true
				}
			}
		}
		if o.log != nil && (i+1)%96 == 0 {
			o.log.Info("replay", "files", i+1, "of", len(upd))
		}
	}
	if feedErr != nil {
		cancel() // unblock the producers before waiting for them
	}
	if err := g.Wait(); err != nil && feedErr == nil {
		feedErr = err
	}
	if feedErr != nil {
		return hijackSeen{}, feedErr
	}
	if err := ctx.Err(); err != nil {
		return hijackSeen{}, fmt.Errorf("rank2: %w", err)
	}
	rep.Replay = append(rep.Replay, fmt.Sprintf("seeded from the table dump at %s; %d later dumps not applied (ingest resyncs with them)",
		dump.UTC().Format(time.RFC3339), max(dumps-1, 0)))
	label := func(m map[int]bool) []string {
		var out []string
		for s := range m {
			out = append(out, fmt.Sprintf("%s AS%d", peers[s].Addr, peers[s].ASN))
		}
		slices.Sort(out)
		return out
	}
	return hijackSeen{all: label(seenAll), inSpanNew: label(seenSpan)}, nil
}

// childChangedAt reports whether prefix id has an event at Unix time t.
func childChangedAt(ix *index.Index, id int32, t int64) bool {
	ev := ix.Ev[ix.Off[id]:ix.Off[id+1]]
	rel := t - ix.Base
	_, found := slices.BinarySearchFunc(ev, rel, func(e index.Event, r int64) int { return cmp.Compare(int64(e.T), r) })
	return found
}

// writeConflicts writes doc to the directory store and, with -upload, the bucket.
func writeConflicts(ctx context.Context, o rank2Opts, doc servedConflicts) ([]string, error) {
	st, err := store.NewDir(o.storeDir)
	if err != nil {
		return nil, err
	}
	bucket := o.bucket
	if bucket == "" {
		bucket = envFileValue(".env.gcp", "BUCKET")
	}
	if o.upload && bucket == "" {
		return nil, errors.New("rank2: no bucket: -bucket, $RR_BUCKET or BUCKET in .env.gcp")
	}
	return conflictsDest{st: st, bucket: bucket, upload: o.upload}.write(ctx, o.storeDir, doc)
}
