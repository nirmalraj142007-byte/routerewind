package main

// rrtool detect: the blind detector run (blueprint §6 DDR-11/DDR-13, R5, V4).
//
//	rrtool detect -dataset incident -root data/raw -from 2018-04-24T08:00:00Z -to 2018-04-24T16:00:00Z -peers data/peers-2018.json -out results
//
//  1. Every input file the window uses is checked against its SHA-256 in
//     -lock. The index is built with ingest.Full into a directory store under
//     the dataset's prefix (reused if that store already holds a generation of
//     exactly this window and these peers) and kept IPv4-only. It is also
//     written as segments/<dataset>/<date>.rrwd for serving.
//  2. Detect runs over [from, to); the conflicts are ranked by DDR-13 and the
//     two alternatives (internal/detect/ranking.go, pre-registered).
//  3. Only then are the hijack rows looked up: ranked conflicts whose child
//     lies inside 205.251.192.0/21 and whose child origins contain AS10297.
//  4. Writes results/raw/detector/<dataset>-<date>-local.json (every
//     conflict, with its three ranks) and results/detector.md.
//  5. Writes conflicts/<dataset>-<year>/gen-<gen>.json (DDR-13 order) to the
//     directory store and uploads it to the bucket under the same name.

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/detect"
	"github.com/nirmalraj142007-byte/routerewind/internal/fetch"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/ingest"
	"github.com/nirmalraj142007-byte/routerewind/internal/manifest"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
	"github.com/nirmalraj142007-byte/routerewind/internal/segment"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

// passRank is the pre-registered pass bar: the hijack's best DDR-13 rank
// must be at most this (blueprint §10, §15 item 4).
const passRank = 10

// rankingSubject starts the message of the commit that pre-registered
// ranking.go (scripts/check-ranking.sh).
const rankingSubject = "Pre-register conflict ranking"

type detectOpts struct {
	dataset, root, collector, peersPath, out, storeDir, lockPath, bucket, groundTruth, notes string
	from, to                                                                                 time.Time
	upload                                                                                   bool
}

func parseDetectFlags(args []string) (detectOpts, error) {
	var o detectOpts
	fs := flag.NewFlagSet("detect", flag.ContinueOnError)
	fs.StringVar(&o.dataset, "dataset", "incident", "dataset name: the store prefix and the name of the outputs")
	fs.StringVar(&o.root, "root", "data/raw", "raw data root")
	fs.StringVar(&o.collector, "collector", "route-views2", "RouteViews collector")
	fs.StringVar(&o.peersPath, "peers", "data/peers.json", "peers JSON file")
	fs.StringVar(&o.out, "out", "results", "results directory")
	fs.StringVar(&o.storeDir, "store", "data/store", "directory store for the generation and the conflicts file")
	fs.StringVar(&o.lockPath, "lock", "data/lock.json", "lock file with the SHA-256 of every input file")
	fs.StringVar(&o.bucket, "bucket", os.Getenv("RR_BUCKET"), "bucket for the conflicts file (default $RR_BUCKET, else BUCKET in .env.gcp)")
	fs.StringVar(&o.groundTruth, "ground-truth", "results/raw/detector/ground-truth.txt", "committed ground truth: prefix and hijack origin per line")
	fs.StringVar(&o.notes, "notes", "", "markdown written after the run, appended to detector.md as is (default results/raw/detector/<dataset>-notes.md if present)")
	fs.BoolVar(&o.upload, "upload", true, "upload the conflicts file to the bucket")
	from := fs.String("from", "", "start of the window, RFC 3339 (required)")
	to := fs.String("to", "", "end of the window (exclusive), RFC 3339 (required)")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("detect: unexpected arguments: %v", fs.Args())
	}
	for _, f := range []struct {
		name, value string
		t           *time.Time
	}{{"-from", *from, &o.from}, {"-to", *to, &o.to}} {
		t, err := time.Parse(time.RFC3339, f.value)
		if err != nil {
			return o, fmt.Errorf("detect: %s: %w", f.name, err)
		}
		*f.t = t.UTC()
	}
	if !o.from.Before(o.to) {
		return o, fmt.Errorf("detect: empty window: from %s, to %s", *from, *to)
	}
	if o.dataset == "" || strings.ContainsAny(o.dataset, "/\\.") {
		return o, fmt.Errorf("detect: bad -dataset %q", o.dataset)
	}
	if o.notes == "" {
		o.notes = filepath.Join(o.out, "raw", "detector", o.dataset+"-notes.md")
	}
	return o, nil
}

// --- report model ---

type conflictJSON struct {
	RankDDR13       int      `json:"rank_ddr13,omitempty"` // 0: began at the window's start, not ranked
	RankDuration    int      `json:"rank_duration,omitempty"`
	RankAddresses   int      `json:"rank_addresses,omitempty"`
	Child           string   `json:"child"`
	ChildOrigins    []uint32 `json:"child_origins"`
	Ancestor        string   `json:"ancestor"`
	AncestorOrigins []uint32 `json:"ancestor_origins"`
	Start           string   `json:"start"`
	End             string   `json:"end"`
	DurationS       int64    `json:"duration_s"`
	PeersSeen       uint8    `json:"peers_seen"`
	Addresses       uint64   `json:"addresses"`
	BeganInWindow   bool     `json:"began_in_window"`
	Hijack          bool     `json:"hijack"`
}

type commitInfo struct {
	Hash string `json:"hash"`
	Time string `json:"time"`
}

type groundTruthRow struct {
	Prefix        string `json:"prefix"`
	Origin        uint32 `json:"origin"`
	BestRankDDR13 int    `json:"best_rank_ddr13"` // 0: not among the ranked conflicts
}

type detectReport struct {
	Where       string `json:"where"`
	CPU         string `json:"cpu"`
	GOMAXPROCS  int    `json:"gomaxprocs"`
	GoVersion   string `json:"go_version"`
	GeneratedAt string `json:"generated_at"`

	Dataset   string   `json:"dataset"`
	Collector string   `json:"collector"`
	From      string   `json:"from"`
	To        string   `json:"to"`
	Peers     int      `json:"peers"`
	PeersFile string   `json:"peers_file"`
	PeersSHA  string   `json:"peers_sha256"`
	PeerList  []string `json:"peer_list"`

	LockFiles   int      `json:"lock_files_verified"`
	InputFiles  []string `json:"input_files"`
	Gen         uint64   `json:"gen"`
	Reused      bool     `json:"generation_reused"`
	Segment     string   `json:"segment"`
	Serving     string   `json:"serving_segment"`
	E           int      `json:"events"`
	P           int      `json:"prefixes"`
	IPv6Dropped int      `json:"ipv6_prefixes_dropped"`
	Gaps        int      `json:"gaps"`
	BuildS      float64  `json:"build_seconds"`

	Ranking         commitInfo `json:"ranking_commit"`
	RunHEAD         commitInfo `json:"run_head"`
	DetectorAtRun   string     `json:"detector_files_at_run"`
	RankingSHA256   string     `json:"ranking_go_sha256"`
	HijackNet       string     `json:"hijack_net"`
	HijackOrigin    uint32     `json:"hijack_origin"`
	GroundTruthFile string     `json:"ground_truth_file"`
	PreRun          []string   `json:"pre_run_commits"` // ground truth and peers: where committed, as seen at run time

	Stats         detect.Stats     `json:"stats"`
	DetectSeconds float64          `json:"detect_wall_seconds"`
	N             int              `json:"n_conflicts"`
	NInWindow     int              `json:"n_began_in_window"`
	BestDDR13     int              `json:"best_hijack_rank_ddr13"` // 0: no hijack row ranked
	Pass          bool             `json:"pass"`
	GroundTruth   []groundTruthRow `json:"ground_truth"`
	Hijack        []conflictJSON   `json:"hijack_rows"`
	// Conflicts: every ranked conflict in DDR-13 order, then the unranked
	// (began at the window's start) hijack rows. All N are in the store's
	// conflicts/<dataset>-<year>/gen-<gen>-all.jsonl.
	Conflicts []conflictJSON `json:"conflicts"`
	NUnranked int            `json:"n_unranked_not_listed"`
	Objects   []string       `json:"objects_written"`
	Notes     []string       `json:"notes,omitempty"`
}

// bucketConflicts is conflicts/<dataset>-<year>/gen-<gen>.json, the shape of
// GET /v1/conflicts (docs/api.md) with every item.
type bucketConflicts struct {
	Dataset       string       `json:"dataset"`
	Generation    uint64       `json:"generation"`
	Ranking       string       `json:"ranking"`
	RankingCommit string       `json:"ranking_commit"`
	From          string       `json:"from"`
	To            string       `json:"to"`
	Total         int          `json:"total"`
	Items         []bucketItem `json:"items"`
}

type bucketItem struct {
	Rank            int      `json:"rank"`
	Child           string   `json:"child"`
	ChildOrigins    []uint32 `json:"child_origins"`
	Ancestor        string   `json:"ancestor"`
	AncestorOrigins []uint32 `json:"ancestor_origins"`
	Start           string   `json:"start"`
	End             string   `json:"end"`
	PeersSeen       uint8    `json:"peers_seen"`
	Addresses       uint64   `json:"addresses"`
}

func runDetect(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	o, err := parseDetectFlags(args)
	if err != nil {
		return err
	}
	peers, err := loadPeers(o.peersPath)
	if err != nil {
		return err
	}
	peersRaw, err := os.ReadFile(o.peersPath)
	if err != nil {
		return fmt.Errorf("detect: %w", err)
	}
	peersSum := sha256.Sum256(peersRaw)
	rep := &detectReport{
		Where: "local", CPU: cpuModel(), GOMAXPROCS: runtime.GOMAXPROCS(0), GoVersion: runtime.Version(),
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Dataset:     o.dataset, Collector: o.collector,
		From: o.from.Format(time.RFC3339), To: o.to.Format(time.RFC3339),
		Peers: len(peers), PeersFile: filepath.ToSlash(o.peersPath), PeersSHA: hex.EncodeToString(peersSum[:]),
		HijackNet: hijackNet.String(), HijackOrigin: hijackOrigin, GroundTruthFile: filepath.ToSlash(o.groundTruth),
	}
	for _, p := range peers {
		rep.PeerList = append(rep.PeerList, fmt.Sprintf("%s AS%d", p.Addr, p.ASN))
	}
	// Provenance first, before anything reads the data.
	rep.Ranking, rep.RankingSHA256, rep.RunHEAD, rep.DetectorAtRun = provenance(ctx)
	rep.PreRun = []string{fileCommit(ctx, o.groundTruth), fileCommit(ctx, o.peersPath)}
	truth, err := readGroundTruth(o.groundTruth)
	if err != nil {
		return err
	}

	// 1. Inputs, index, serving segment.
	src := ingest.DirSource{Root: o.root, Collector: o.collector}
	if rep.InputFiles, err = verifyInputs(ctx, src, o); err != nil {
		return err
	}
	rep.LockFiles = len(rep.InputFiles)
	log.Info("detect: inputs verified against the lock", "files", rep.LockFiles)

	st, err := store.NewDir(o.storeDir)
	if err != nil {
		return err
	}
	began := time.Now()
	ix, ref, reused, err := incidentIndex(ctx, st, src, o, peers, log)
	if err != nil {
		return err
	}
	rep.BuildS = time.Since(began).Seconds()
	rep.Gen, rep.Reused, rep.Segment = ref.Gen, reused, ref.Segment
	if ix, rep.IPv6Dropped, err = ipv4Only(ix); err != nil {
		return err
	}
	rep.E, rep.P, rep.Gaps = len(ix.Ev), len(ix.Prefixes), len(ix.Gaps)
	rep.Serving = path.Join("segments", o.dataset, o.from.Format("2006-01-02")+".rrwd")
	var seg bytes.Buffer
	if _, _, err := segment.Write(&seg, ix, segment.Meta{Gen: ix.Gen, CodeVersion: codeVersion(log)}); err != nil {
		return fmt.Errorf("detect: %w", err)
	}
	if err := createOnce(ctx, st, rep.Serving, seg.Bytes()); err != nil {
		return fmt.Errorf("detect: %w", err)
	}
	rep.Objects = append(rep.Objects, path.Join(o.storeDir, rep.Serving))
	log.Info("detect: index", "gen", ix.Gen, "reused", reused, "E", rep.E, "P", rep.P, "ipv6_dropped", rep.IPv6Dropped)

	// 2. Detect and rank. Nothing above or here looks at the hijack.
	began = time.Now()
	cs, stats, err := detect.Detect(ctx, ix, o.from.Unix(), o.to.Unix(), detect.Options{})
	if err != nil {
		return fmt.Errorf("detect: %w", err)
	}
	rep.DetectSeconds = time.Since(began).Seconds()
	rep.Stats, rep.N = stats, len(cs)
	if stats.Truncated {
		rep.Notes = append(rep.Notes, fmt.Sprintf("output truncated at %d conflicts", len(cs)))
	}
	windowStart := o.from.Unix()
	ddr := detect.RankDDR13(cs, windowStart)
	byDur := detect.RankByDuration(cs, windowStart)
	byAddr := detect.RankByAddresses(cs, windowStart)
	rep.NInWindow = len(ddr)
	rankOf := func(rs []detect.Ranked) map[detect.Conflict]int {
		m := make(map[detect.Conflict]int, len(rs))
		for _, r := range rs {
			m[r.C] = r.Rank
		}
		return m
	}
	rDur, rAddr := rankOf(byDur), rankOf(byAddr)
	log.Info("detect: ranked", "conflicts", rep.N, "began_in_window", rep.NInWindow, "steps", stats.Steps)

	// 3. Only now: the hijack rows.
	isHijack := func(c detect.Conflict) bool {
		return hijackNet.Contains(ix.Prefix(uint32(c.Child)).Addr()) && //nolint:gosec // ids >= 0
			slices.Contains(setASNs(ix, c.ChildSet), hijackOrigin)
	}
	row := func(c detect.Conflict, rank int) conflictJSON {
		return conflictJSON{
			RankDDR13: rank, RankDuration: rDur[c], RankAddresses: rAddr[c],
			Child:        ix.Prefix(uint32(c.Child)).String(),    //nolint:gosec // ids >= 0
			Ancestor:     ix.Prefix(uint32(c.Ancestor)).String(), //nolint:gosec // ids >= 0
			ChildOrigins: setASNs(ix, c.ChildSet), AncestorOrigins: setASNs(ix, c.AncSet),
			Start: unixRFC(c.Start), End: unixRFC(c.End), DurationS: c.End - c.Start,
			PeersSeen: c.PeersSeen, Addresses: c.Addresses,
			BeganInWindow: c.Start > windowStart, Hijack: isHijack(c),
		}
	}
	// all: the ranked in DDR-13 order, then the unranked in Detect's order.
	// The report keeps the ranked and the unranked hijack rows; the full list
	// goes to the store only (it runs to tens of MB).
	all := make([]conflictJSON, 0, len(cs))
	for _, r := range ddr {
		all = append(all, row(r.C, r.Rank))
	}
	for _, c := range cs {
		if c.Start <= windowStart {
			all = append(all, row(c, 0))
		}
	}
	rep.Conflicts = slices.Clone(all[:len(ddr)])
	rep.NUnranked = len(all) - len(ddr)
	for _, c := range all[len(ddr):] {
		if c.Hijack {
			rep.Conflicts = append(rep.Conflicts, c)
		}
	}
	for _, c := range all {
		if c.Hijack {
			rep.Hijack = append(rep.Hijack, c)
			if c.RankDDR13 > 0 && (rep.BestDDR13 == 0 || c.RankDDR13 < rep.BestDDR13) {
				rep.BestDDR13 = c.RankDDR13
			}
		}
	}
	rep.Pass = rep.BestDDR13 > 0 && rep.BestDDR13 <= passRank
	for _, g := range truth {
		gt := groundTruthRow{Prefix: g.prefix.String(), Origin: g.origin}
		for _, c := range rep.Conflicts {
			if c.RankDDR13 > 0 && c.Child == gt.Prefix && slices.Contains(c.ChildOrigins, g.origin) {
				gt.BestRankDDR13 = c.RankDDR13
				break // rows are in DDR-13 order
			}
		}
		rep.GroundTruth = append(rep.GroundTruth, gt)
	}

	// 5. The conflicts file, in the store and the bucket.
	bc := bucketConflicts{
		Dataset: o.dataset + "-" + o.from.Format("2006"), Generation: ix.Gen,
		Ranking: "DDR-13@" + short(rep.Ranking.Hash), RankingCommit: rep.Ranking.Hash,
		From: rep.From, To: rep.To, Total: len(ddr), Items: make([]bucketItem, 0, len(ddr)),
	}
	for _, c := range rep.Conflicts[:len(ddr)] {
		bc.Items = append(bc.Items, bucketItem{
			Rank: c.RankDDR13, Child: c.Child, ChildOrigins: c.ChildOrigins, Ancestor: c.Ancestor,
			AncestorOrigins: c.AncestorOrigins, Start: c.Start, End: c.End, PeersSeen: c.PeersSeen, Addresses: c.Addresses,
		})
	}
	bb, err := json.MarshalIndent(bc, "", " ")
	if err != nil {
		return fmt.Errorf("detect: %w", err)
	}
	bb = append(bb, '\n')
	name := path.Join("conflicts", bc.Dataset, fmt.Sprintf("gen-%d.json", ix.Gen))
	if err := createOnce(ctx, st, name, bb); err != nil {
		return fmt.Errorf("detect: %w", err)
	}
	rep.Objects = append(rep.Objects, path.Join(o.storeDir, name))
	var lines bytes.Buffer
	enc := json.NewEncoder(&lines)
	for _, c := range all {
		if err := enc.Encode(c); err != nil {
			return fmt.Errorf("detect: %w", err)
		}
	}
	allName := path.Join("conflicts", bc.Dataset, fmt.Sprintf("gen-%d-all.jsonl", ix.Gen))
	if err := createOnce(ctx, st, allName, lines.Bytes()); err != nil {
		return fmt.Errorf("detect: %w", err)
	}
	rep.Objects = append(rep.Objects, path.Join(o.storeDir, allName))
	if o.upload {
		dst, err := uploadConflicts(ctx, o.bucket, name, bb)
		if err != nil {
			return err
		}
		rep.Objects = append(rep.Objects, dst)
	}

	// 4. The reports.
	raw, md, err := writeDetectReport(o, rep)
	if err != nil {
		return err
	}
	verdict := fmt.Sprintf("FAIL (R = %d > %d)", rep.BestDDR13, passRank)
	switch {
	case rep.Pass:
		verdict = fmt.Sprintf("PASS (R = %d <= %d)", rep.BestDDR13, passRank)
	case rep.BestDDR13 == 0:
		verdict = "FAIL (no hijack conflict among the ranked)"
	}
	_, err = fmt.Fprintf(stdout, "detect: N = %d conflicts, %d began in window; hijack rows %d; best DDR-13 rank %d: %s\nwrote %s, %s; objects: %s\n",
		rep.N, rep.NInWindow, len(rep.Hijack), rep.BestDDR13, verdict, raw, md, strings.Join(rep.Objects, ", "))
	return err
}

// verifyInputs lists the files ingest.Full will read for [from, to) and
// checks each against its SHA-256 in the lock.
func verifyInputs(ctx context.Context, src ingest.DirSource, o detectOpts) ([]string, error) {
	lock, err := fetch.ReadLock(o.lockPath)
	if err != nil {
		return nil, fmt.Errorf("detect: %w", err)
	}
	sums := lock.Checksums()
	files, err := src.Files(ctx, o.from.Add(-time.Nanosecond), o.to)
	if err != nil {
		return nil, fmt.Errorf("detect: %w", err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("detect: no input files for [%s, %s) under %s", o.from, o.to, o.root)
	}
	var names []string
	for _, f := range files {
		rel := path.Join(o.collector, f.Name)
		e, ok := sums[rel]
		if !ok {
			return nil, fmt.Errorf("detect: %s is not in %s", rel, o.lockPath)
		}
		b, err := os.ReadFile(filepath.Join(o.root, filepath.FromSlash(rel))) //nolint:gosec // operator-supplied data root
		if err != nil {
			return nil, fmt.Errorf("detect: %w", err)
		}
		if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != e.SHA256 {
			return nil, fmt.Errorf("detect: %s: SHA-256 %x, lock says %s", rel, sum, e.SHA256)
		}
		names = append(names, rel)
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("detect: %w", err)
		}
	}
	return names, nil
}

// incidentIndex returns the current generation of the dataset's prefix in
// st when it covers exactly [from, to) with these peers; otherwise it builds
// one with ingest.Full.
func incidentIndex(ctx context.Context, st store.Store, src ingest.Source, o detectOpts, peers []mrt.PeerKey, log *slog.Logger) (*index.Index, manifest.GenRef, bool, error) {
	want := make([]string, 0, len(peers))
	for _, p := range peers {
		want = append(want, fmt.Sprintf("%s AS%d", p.Addr, p.ASN))
	}
	m, _, err := manifest.Read(ctx, st, manifest.Name(o.dataset))
	if err != nil {
		return nil, manifest.GenRef{}, false, fmt.Errorf("detect: %w", err)
	}
	if m.Current.Gen != 0 && slices.Equal(m.Peers, want) && m.Collector == o.collector {
		ix, err := loadRef(ctx, st, m.Current)
		if err != nil {
			return nil, manifest.GenRef{}, false, err
		}
		if ix.Base == o.from.Unix() && ix.End == o.to.Unix() {
			return ix, m.Current, true, nil
		}
	}
	var code string
	if v := codeVersion(log); v != ([20]byte{}) {
		code = hex.EncodeToString(v[:])
	}
	cfg := ingest.Config{
		Env: o.dataset, Collector: o.collector, Peers: peers, WindowDays: 1, CodeVersion: code, Log: log,
	}
	res, err := ingest.Full(ctx, cfg, src, st, o.from, o.to)
	if err != nil {
		return nil, manifest.GenRef{}, false, fmt.Errorf("detect: %w", err)
	}
	if res.LostRace {
		return nil, manifest.GenRef{}, false, errors.New("detect: another run committed the dataset's manifest first; run again")
	}
	if m, _, err = manifest.Read(ctx, st, manifest.Name(o.dataset)); err != nil {
		return nil, manifest.GenRef{}, false, fmt.Errorf("detect: %w", err)
	}
	ix, err := loadRef(ctx, st, m.Current)
	if err != nil {
		return nil, manifest.GenRef{}, false, err
	}
	if ix.Base != o.from.Unix() || ix.End != o.to.Unix() {
		return nil, manifest.GenRef{}, false, fmt.Errorf("detect: built window [%s, %s), want [%s, %s): no table dump at -from?",
			unixRFC(ix.Base), unixRFC(ix.End), o.from.Format(time.RFC3339), o.to.Format(time.RFC3339))
	}
	return ix, m.Current, false, nil
}

func loadRef(ctx context.Context, st store.Store, ref manifest.GenRef) (*index.Index, error) {
	b, err := readChecked(ctx, st, ref.Segment, ref.SegmentCRC)
	if err != nil {
		return nil, fmt.Errorf("detect: %w", err)
	}
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != ref.SHA256 {
		return nil, fmt.Errorf("detect: %s: SHA-256 %x, manifest says %s", ref.Segment, sum, ref.SHA256)
	}
	ix, _, err := segment.Load(ctx, bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return nil, fmt.Errorf("detect: load %s: %w", ref.Segment, err)
	}
	if err := ix.Validate(); err != nil {
		return nil, fmt.Errorf("detect: %s: %w", ref.Segment, err)
	}
	return ix, nil
}

// ipv4Only returns ix without its IPv6 prefixes, rebuilt from its own events
// (same window, sets, gaps and generation), and how many were dropped. An
// index with no IPv6 prefix is returned as it is.
func ipv4Only(ix *index.Index) (*index.Index, int, error) {
	v6 := 0
	for id := range ix.Prefixes {
		if !ix.Prefix(uint32(id)).Addr().Is4() { //nolint:gosec // ids fit uint32
			v6++
		}
	}
	if v6 == 0 {
		return ix, 0, nil
	}
	var cs []reduce.Change
	for id := range ix.Prefixes {
		p := ix.Prefix(uint32(id)) //nolint:gosec // ids fit uint32
		if !p.Addr().Is4() {
			continue
		}
		for k := ix.Off[id]; k < ix.Off[id+1]; k++ {
			e := ix.Ev[k]
			cs = append(cs, reduce.Change{T: uint32(ix.Base) + e.T, Prefix: p, Set: e.Set, PeersSeen: ix.PeersSeen[k]}) //nolint:gosec // MRT time range
		}
	}
	slices.SortStableFunc(cs, func(a, b reduce.Change) int { return cmp.Compare(a.T, b.T) })
	sets := make([][]uint32, len(ix.SetOff)-1)
	for s := range sets {
		sets[s] = slices.Clone(ix.ASNs[ix.SetOff[s]:ix.SetOff[s+1]])
	}
	gaps := make([]index.Interval, len(ix.Gaps))
	for i, g := range ix.Gaps {
		gaps[i] = index.Interval{Start: uint32(ix.Base) + g.Start, End: uint32(ix.Base) + g.End} //nolint:gosec // MRT time range
	}
	out, err := index.Build(ix.Base, ix.End, cs, sets, gaps)
	if err != nil {
		return nil, 0, fmt.Errorf("detect: IPv4 index: %w", err)
	}
	if err := out.Validate(); err != nil {
		return nil, 0, fmt.Errorf("detect: IPv4 index: %w", err)
	}
	out.Gen = ix.Gen
	return out, v6, nil
}

func uploadConflicts(ctx context.Context, bucket, name string, b []byte) (string, error) {
	if bucket == "" {
		bucket = envFileValue(".env.gcp", "BUCKET")
	}
	if bucket == "" {
		return "", errors.New("detect: no bucket: -bucket, $RR_BUCKET or BUCKET in .env.gcp (or -upload=false)")
	}
	g, err := store.NewGCS(ctx, bucket)
	if err != nil {
		return "", fmt.Errorf("detect: %w", err)
	}
	defer func() { _ = g.Close() }()
	if err := createOnce(ctx, g, name, b); err != nil {
		return "", fmt.Errorf("detect: upload: %w", err)
	}
	return "gs://" + bucket + "/" + name, nil
}

func setASNs(ix *index.Index, s uint32) []uint32 {
	return slices.Clone(ix.ASNs[ix.SetOff[s]:ix.SetOff[s+1]])
}

func unixRFC(t int64) string { return time.Unix(t, 0).UTC().Format(time.RFC3339) }

func short(h string) string { return h[:min(len(h), 7)] }

type truthRow struct {
	prefix netip.Prefix
	origin uint32
}

// readGroundTruth reads "prefix origin" lines; # starts a comment.
func readGroundTruth(p string) ([]truthRow, error) {
	f, err := os.Open(p) //nolint:gosec // operator-supplied path
	if err != nil {
		return nil, fmt.Errorf("detect: ground truth: %w", err)
	}
	defer func() { _ = f.Close() }() // read-only
	var out []truthRow
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), "#")
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		var r truthRow
		if len(fields) != 2 {
			return nil, fmt.Errorf("detect: ground truth: bad line %q", sc.Text())
		}
		if r.prefix, err = netip.ParsePrefix(fields[0]); err != nil {
			return nil, fmt.Errorf("detect: ground truth: %w", err)
		}
		if _, err := fmt.Sscan(fields[1], &r.origin); err != nil {
			return nil, fmt.Errorf("detect: ground truth: %q: %w", fields[1], err)
		}
		out = append(out, r)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("detect: ground truth: %w", err)
	}
	return out, nil
}

// provenance returns the pre-registration commit of ranking.go, the SHA-256
// of ranking.go on disk, HEAD, and whether the detector's files on disk
// differ from HEAD. Unknown values are "unknown".
func provenance(ctx context.Context) (ranking commitInfo, rankingSum string, head commitInfo, detectorState string) {
	git := func(args ...string) string {
		out, err := gitOut(ctx, args...)
		if err != nil {
			return ""
		}
		return out
	}
	ranking = commitInfo{Hash: "unknown", Time: "unknown"}
	for line := range strings.Lines(git("log", "--format=%H %cI %s")) {
		f := strings.SplitN(strings.TrimSpace(line), " ", 3)
		if len(f) == 3 && strings.HasPrefix(f[2], rankingSubject) {
			ranking = commitInfo{Hash: f[0], Time: f[1]}
			break
		}
	}
	rankingSum = "unknown"
	if b, err := os.ReadFile(filepath.Join("internal", "detect", "ranking.go")); err == nil {
		s := sha256.Sum256(b)
		rankingSum = hex.EncodeToString(s[:])
	}
	head = commitInfo{Hash: "unknown", Time: "unknown"}
	if f := strings.Fields(git("log", "-1", "--format=%H %cI")); len(f) == 2 {
		head = commitInfo{Hash: f[0], Time: f[1]}
	}
	detectorState = "unknown"
	if head.Hash != "unknown" {
		if d := git("status", "--porcelain", "--", "internal/detect/detect.go", "internal/detect/ranking.go"); d == "" {
			detectorState = "internal/detect/detect.go and ranking.go identical to HEAD"
		} else {
			detectorState = "modified from HEAD: " + strings.ReplaceAll(d, "\n", "; ")
		}
	}
	return ranking, rankingSum, head, detectorState
}

// gitOut runs git with fixed subcommands and paths from this tool's flags
// and returns its trimmed output.
func gitOut(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", args...).Output() //nolint:gosec // fixed git subcommands; paths are the operator's own flags
	return strings.TrimSpace(string(out)), err
}

// fileCommit says in which commit file was last changed, when, whether the
// copy on disk is that commit's, and whether origin/main contains it.
func fileCommit(ctx context.Context, file string) string {
	git := func(args ...string) (string, error) { return gitOut(ctx, args...) }
	f := filepath.ToSlash(file)
	last, err := git("log", "-1", "--format=%H %cI", "--", f)
	h := strings.Fields(last)
	if err != nil || len(h) != 2 {
		return fmt.Sprintf("`%s`: not committed", f)
	}
	state := "unmodified at run time"
	if d, err := git("status", "--porcelain", "--", f); err != nil || d != "" {
		state = "MODIFIED at run time"
	}
	pushed := "not on origin/main"
	if out, err := git("branch", "-r", "--contains", h[0]); err == nil && strings.Contains(out, "origin/main") {
		pushed = "pushed to origin/main"
	}
	return fmt.Sprintf("`%s`: committed in `%s` at %s, %s, %s", f, short(h[0]), h[1], state, pushed)
}

// --- reports ---

func writeDetectReport(o detectOpts, rep *detectReport) (raw, md string, err error) {
	dir := filepath.Join(o.out, "raw", "detector")
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // results are public
		return "", "", fmt.Errorf("detect: %w", err)
	}
	b, err := json.MarshalIndent(rep, "", " ")
	if err != nil {
		return "", "", fmt.Errorf("detect: %w", err)
	}
	raw = filepath.Join(dir, fmt.Sprintf("%s-%s-local.json", o.dataset, o.from.Format("2006-01-02")))
	if err := os.WriteFile(raw, append(b, '\n'), 0o644); err != nil { //nolint:gosec // results are public
		return "", "", fmt.Errorf("detect: %w", err)
	}
	var sb strings.Builder
	renderDetector(&sb, rep, raw)
	switch notes, err := os.ReadFile(o.notes); {
	case err == nil:
		fmt.Fprintf(&sb, "\n## Notes written after the run\n\nFrom `%s`, appended as is. Nothing in them changed the detector, the ranking, the thresholds or the peer rule.\n\n%s", filepath.ToSlash(o.notes), notes)
	case !errors.Is(err, os.ErrNotExist):
		return "", "", fmt.Errorf("detect: notes: %w", err)
	}
	md = filepath.Join(o.out, "detector.md")
	if err := os.WriteFile(md, []byte(sb.String()), 0o644); err != nil { //nolint:gosec // results are public
		return "", "", fmt.Errorf("detect: %w", err)
	}
	return raw, md, nil
}

func asList(as []uint32) string {
	s := make([]string, len(as))
	for i, a := range as {
		s[i] = fmt.Sprintf("AS%d", a)
	}
	return strings.Join(s, " ")
}

func clockOf(rfc string) string {
	t, err := time.Parse(time.RFC3339, rfc)
	if err != nil {
		return rfc
	}
	return t.Format("15:04:05")
}

func rankStr(r int) string {
	if r == 0 {
		return "not ranked"
	}
	return fmt.Sprint(r)
}

func renderDetector(w *strings.Builder, rep *detectReport, raw string) {
	p := func(format string, a ...any) { fmt.Fprintf(w, format, a...) }
	from, _ := time.Parse(time.RFC3339, rep.From)
	to, _ := time.Parse(time.RFC3339, rep.To)
	p("# Blind detector run: %s\n\n", rep.Dataset)
	p("local · %s · window %s %s-%s UTC · %s · %d peers\n\n", rep.CPU, from.Format("2006-01-02"), from.Format("15:04"), to.Format("15:04"), rep.Collector, rep.Peers)
	p("Generated by `go run ./cmd/rrtool detect` (%s, GOMAXPROCS=%d) at %s. Raw: `%s` (every conflict with its three ranks).\n\n",
		rep.GoVersion, rep.GOMAXPROCS, rep.GeneratedAt, filepath.ToSlash(raw))

	p("## Result\n\n")
	p("- **N = %d conflicts** in [%s, %s); **%d began inside the window** and are ranked (DDR-13 keeps only those). The other %d were already on at the window's start.\n", rep.N, rep.From, rep.To, rep.NInWindow, rep.NUnranked)
	switch {
	case rep.Pass:
		p("- Best DDR-13 rank of a hijack row: **R = %d of %d. PASS (R <= %d)**, the bar pre-registered in blueprint §10.\n", rep.BestDDR13, rep.NInWindow, passRank)
	case rep.BestDDR13 > 0:
		p("- Best DDR-13 rank of a hijack row: **R = %d of %d. FAIL (R = %d > %d)**, the bar pre-registered in blueprint §10.\n", rep.BestDDR13, rep.NInWindow, rep.BestDDR13, passRank)
	default:
		p("- **FAIL**: no ranked conflict is a hijack row (child in %s with AS%d among its origins).\n", rep.HijackNet, rep.HijackOrigin)
	}
	p("- Ranking: `internal/detect/ranking.go` pre-registered in commit `%s` at %s; its SHA-256 at run time `%s`.\n", rep.Ranking.Hash, rep.Ranking.Time, short12(rep.RankingSHA256))
	p("- Run: %s, on HEAD `%s` (%s); %s. `scripts/check-ranking.sh` (CI) fails if ranking.go ever differs from the pre-registration commit.\n", rep.GeneratedAt, rep.RunHEAD.Hash, rep.RunHEAD.Time, rep.DetectorAtRun)
	for _, s := range rep.PreRun {
		p("- %s\n", s)
	}
	p("\n")

	p("## Hijack rows\n\n")
	p("Looked up only after ranking: ranked conflicts whose child lies inside %s and whose child origins contain AS%d.\n\n", rep.HijackNet, rep.HijackOrigin)
	if len(rep.Hijack) == 0 {
		p("None.\n\n")
	} else {
		p("| child | child origins | ancestor | ancestor origins | start | end | peers | DDR-13 | by duration | by addresses |\n| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
		for _, c := range rep.Hijack {
			p("| %s | %s | %s | %s | %s | %s | %d | %s | %s | %s |\n", c.Child, asList(c.ChildOrigins), c.Ancestor, asList(c.AncestorOrigins),
				clockOf(c.Start), clockOf(c.End), c.PeersSeen, rankStr(c.RankDDR13), rankStr(c.RankDuration), rankStr(c.RankAddresses))
		}
		p("\n")
	}
	p("Ground truth coverage (best DDR-13 rank of a conflict on that /24 with the hijack origin):\n\n| prefix | origin | best DDR-13 rank |\n| --- | --- | --- |\n")
	for _, g := range rep.GroundTruth {
		p("| %s | AS%d | %s |\n", g.Prefix, g.Origin, rankStr(g.BestRankDDR13))
	}
	p("\n")

	p("## Top 20 under DDR-13\n\nPeers descending, then addresses descending, then start. Times UTC on %s.\n\n", from.Format("2006-01-02"))
	p("| rank | child | child origins | ancestor | ancestor origins | start | end | peers | addresses |\n| --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	for _, c := range rep.Conflicts[:min(20, rep.NInWindow)] {
		mark := ""
		if c.Hijack {
			mark = " **(hijack)**"
		}
		p("| %d | %s%s | %s | %s | %s | %s | %s | %d | %d |\n", c.RankDDR13, c.Child, mark, asList(c.ChildOrigins), c.Ancestor, asList(c.AncestorOrigins),
			clockOf(c.Start), clockOf(c.End), c.PeersSeen, c.Addresses)
	}
	p("\n")

	p("## Top 5 non-hijack conflicts under DDR-13\n\n")
	n := 0
	for _, c := range rep.Conflicts[:rep.NInWindow] {
		if c.Hijack {
			continue
		}
		if n++; n > 5 {
			break
		}
		p("%d. #%d %s\n", n, c.RankDDR13, describe(c, to))
	}
	p("\n")

	p("## Stats\n\n| | |\n| --- | --- |\n")
	p("| input files (SHA-256 checked against data/lock.json) | %d |\n", rep.LockFiles)
	p("| generation | %d (%s)%s |\n", rep.Gen, rep.Segment, map[bool]string{true: ", reused", false: ""}[rep.Reused])
	p("| serving segment | %s |\n", rep.Serving)
	p("| index build (ingest.Full) | %.1f s |\n", rep.BuildS)
	p("| events E | %d |\n", rep.E)
	p("| prefixes swept | %d |\n", rep.Stats.Prefixes)
	p("| internal (timelines memoized) | %d |\n", rep.Stats.Internal)
	p("| IPv6 prefixes dropped | %d |\n", rep.IPv6Dropped)
	p("| coverage gaps | %d |\n", rep.Gaps)
	p("| steps | %d |\n", rep.Stats.Steps)
	p("| peak stack segments | %d |\n", rep.Stats.PeakStackSegs)
	p("| truncated | %v |\n", rep.Stats.Truncated)
	p("| Detect wall time | %.3f s |\n", rep.DetectSeconds)
	p("\nPrediction P9 (results/PREDICTIONS.md): rank <= 10 and N between 100 and 100,000. N = %d, ranked %d.\n\n", rep.N, rep.NInWindow)
	if len(rep.Notes) > 0 {
		p("## Notes\n\n")
		for _, n := range rep.Notes {
			p("- %s\n", n)
		}
		p("\n")
	}
	p("Objects written: %s.\n", strings.Join(rep.Objects, ", "))
}

func short12(s string) string { return s[:min(len(s), 12)] }

// describe is a one-line factual summary of a conflict.
func describe(c conflictJSON, windowEnd time.Time) string {
	end := "ended " + clockOf(c.End)
	if e, err := time.Parse(time.RFC3339, c.End); err == nil && !e.Before(windowEnd) {
		end = "still on at the window's end"
	}
	shared := 0
	for _, a := range c.ChildOrigins {
		if slices.Contains(c.AncestorOrigins, a) {
			shared++
		}
	}
	rel := "no origin in common with the cover"
	if shared > 0 {
		rel = fmt.Sprintf("%d of %d child origins also originate the cover (multi-origin child)", shared, len(c.ChildOrigins))
	}
	return fmt.Sprintf("%s from %s inside %s from %s: began %s, %s (%s); %d peers; %s.",
		c.Child, asList(c.ChildOrigins), c.Ancestor, asList(c.AncestorOrigins), clockOf(c.Start), end,
		(time.Duration(c.DurationS) * time.Second).String(), c.PeersSeen, rel)
}
