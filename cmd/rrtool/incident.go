package main

// rrtool incident: the 2018 Route 53 hijack's timing in the incident index,
// against three published sources, and what the RouteViews dumps and CAIDA's
// prefix2as file report for the hijacked /24s (blueprint §10, R63, R64, G2).
//
//	rrtool incident -root data/raw -out results
//
//  1. Inputs are checked against the lock; the incident index is the dataset's
//     current generation (rrtool detect built it), as detect uses it.
//  2. Per /24 of 205.251.192.0/21: the first second a set containing AS10297
//     starts and the second it ends. peers_seen is the index's count at an
//     origin-set change (the reducer snapshots it only then, so it is not a
//     maximum over time); the selected peers that announced AS10297 for the
//     /24 at any time are counted from the update files.
//  3. Per RIB dump of the window: the selected peers' union of origins per
//     prefix (baseline.SnapshotBuilder, the streaming form of SnapshotFromRIB),
//     looked up by LPM; and what any peer of the dump carried.
//  4. CAIDA routeviews-rv2-<date>-<HHMM>.pfx2as.gz: snapshot time from the
//     file name; origin per /24 (exact) and by covering prefix.
//  5. Writes results/incident.md and results/raw/incident/incident-<date>-local.json.

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/baseline"
	"github.com/nirmalraj142007-byte/routerewind/internal/fetch"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/ingest"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

// The three published sources' timestamps, UTC on 2018-04-24 (blueprint §10).
// Each source gives a start and an end: six deltas.
const (
	srcStart   = "11:05:41" // Isolario, via the Internet Society write-up
	srcStartCF = "11:05:00" // Cloudflare: "approximately 11:05:00"
	srcStartOr = "11:05:00" // Oracle Internet Intelligence: "from 11:05"
	srcEndA    = "12:55:00" // Cloudflare; also ISOC (Isolario, RIPE Stats) "around 12:55"
	srcEndB    = "13:03:00" // Oracle Internet Intelligence (@InternetIntel): "to 13:03"
	incidentD  = "2018-04-24"
)

// incidentSource is one published report: its start and end and where each
// was read.
type incidentSource struct {
	Name  string `json:"name"`
	Start string `json:"start_utc"`
	End   string `json:"end_utc"`
	URL   string `json:"url"`
	// Deltas of the index's earliest start and latest end, in seconds.
	StartDelta int64 `json:"start_delta_s"`
	EndDelta   int64 `json:"end_delta_s"`
}

// incidentSources are the three reports, in the order of the six-delta table.
func incidentSources() []incidentSource {
	return []incidentSource{
		{Name: "Isolario, via the Internet Society", Start: srcStart, End: srcEndA, URL: urlISOC},
		{Name: "Cloudflare", Start: srcStartCF, End: srcEndA, URL: urlCloudflare},
		{Name: "Oracle Internet Intelligence (@InternetIntel)", Start: srcStartOr, End: srcEndB, URL: urlOracle},
	}
}

// Where each source was read, and an archived copy of it (web.archive.org).
const (
	urlISOC          = "https://www.internetsociety.org/blog/2018/04/amazons-route-53-bgp-hijack/"
	urlISOCArchive   = "https://web.archive.org/web/20180502201855/https://www.internetsociety.org/blog/2018/04/amazons-route-53-bgp-hijack/"
	urlCloudflare    = "https://blog.cloudflare.com/bgp-leaks-and-crypto-currencies"
	urlCFArchive     = "https://web.archive.org/web/20180502200810/https://blog.cloudflare.com/bgp-leaks-and-crypto-currencies/"
	urlOracle        = "https://twitter.com/InternetIntel/status/988792927068610561"
	urlOracleArchive = "https://web.archive.org/web/20210809002507/https://twitter.com/InternetIntel/status/988792927068610561"
)

type incidentOpts struct {
	root, collector, peersPath, out, storeDir, lockPath, dataset string
	from, to                                                     time.Time
}

func parseIncidentFlags(args []string) (incidentOpts, error) {
	var o incidentOpts
	fs := flag.NewFlagSet("incident", flag.ContinueOnError)
	fs.StringVar(&o.root, "root", "data/raw", "raw data root")
	fs.StringVar(&o.collector, "collector", "route-views2", "RouteViews collector")
	fs.StringVar(&o.peersPath, "peers", "data/peers-2018.json", "peers JSON file of the incident index")
	fs.StringVar(&o.out, "out", "results", "results directory")
	fs.StringVar(&o.storeDir, "store", "data/store", "directory store holding the incident dataset")
	fs.StringVar(&o.lockPath, "lock", "data/lock.json", "lock file")
	fs.StringVar(&o.dataset, "dataset", "incident", "store dataset of the incident index")
	from := fs.String("from", "2018-04-24T08:00:00Z", "window start")
	to := fs.String("to", "2018-04-24T16:00:00Z", "window end (exclusive)")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("incident: unexpected arguments: %v", fs.Args())
	}
	var err1, err2 error
	o.from, err1 = time.Parse(time.RFC3339, *from)
	o.to, err2 = time.Parse(time.RFC3339, *to)
	if err := errors.Join(err1, err2); err != nil {
		return o, fmt.Errorf("incident: %w", err)
	}
	o.from, o.to = o.from.UTC(), o.to.UTC()
	return o, nil
}

// --- model ---

type hijackSpan struct {
	Open         bool // still announced at the window end (EndUnix is then the window end)
	StartUnix    int64
	EndUnix      int64
	PeersAtStart int
	PeersMax     int // the most at any origin-set change of the run, not over time
}

type slashRow struct {
	Prefix    string `json:"prefix"`
	Announced bool   `json:"as10297_announced"`
	Intervals int    `json:"intervals"`
	StartS    int64  `json:"start_unix,omitempty"`
	EndS      int64  `json:"end_unix,omitempty"`
	Start     string `json:"start,omitempty"`
	End       string `json:"end,omitempty"`
	// The index's peers_seen when the run began, and the most at any later
	// origin-set change of it (the reducer records peers only at a change).
	PeersAtStart  int `json:"peers_seen_at_start,omitempty"`
	PeersAtChange int `json:"peers_seen_max_at_set_changes,omitempty"`
	// Selected peers that announced AS10297 for this /24 in the window's
	// update files, at any time.
	PeersUpdates int `json:"selected_peers_announcing_in_updates,omitempty"`
	// Deltas: pointers so that a 0 s delta is written, and a /24 never
	// announced has none.
	StartDelta   *int64       `json:"start_delta_s_vs_11_05_41,omitempty"`
	StartDeltaCF *int64       `json:"start_delta_s_vs_11_05_00,omitempty"`
	EndDeltaA    *int64       `json:"end_delta_s_vs_12_55_00,omitempty"`
	EndDeltaB    *int64       `json:"end_delta_s_vs_13_03_00,omitempty"`
	EndDeltaNear *int64       `json:"end_delta_s_vs_nearer,omitempty"`
	Snap2hStart  *snapReflect `json:"two_hourly_start,omitempty"`
	Snap2hEnd    *snapReflect `json:"two_hourly_end,omitempty"`
}

// snapReflect: the first 2-hourly dump that reflects a true start or end.
type snapReflect struct {
	Dump    string `json:"dump,omitempty"`
	At      string `json:"at,omitempty"`
	LagS    int64  `json:"lag_s"`
	Reflect bool   `json:"reflected"`
}

type snapCell struct {
	Origins []uint32 `json:"origins"`
	Matched string   `json:"matched_prefix"` // "" = absent
	Hijack  bool     `json:"has_as10297"`
}

type snapRow struct {
	Kind     string `json:"kind"` // rib | caida
	Name     string `json:"name"`
	At       string `json:"snapshot_time"`
	AtUnix   int64  `json:"snapshot_unix"`
	Prefixes int    `json:"prefixes,omitempty"`
	// Selected peers' union (rib) or the file's single value (caida), by /24.
	Cells map[string]snapCell `json:"by_slash24"`
	// RIB only: the same, over every peer of the dump.
	AllPeers map[string]snapCell `json:"by_slash24_all_peers,omitempty"`
	PeersAll map[string]int      `json:"peers_carrying_as10297_all_peers,omitempty"`
	Exact    map[string]bool     `json:"exact_slash24_present,omitempty"`
	Note     string              `json:"note,omitempty"`
}

type incidentReport struct {
	Where       string `json:"where"`
	CPU         string `json:"cpu"`
	GoVersion   string `json:"go_version"`
	GeneratedAt string `json:"generated_at"`
	Window      string `json:"window"`
	PeersFile   string `json:"peers_file"`
	Peers       int    `json:"peers"`
	Gen         uint64 `json:"index_generation"`
	Inputs      int    `json:"input_files_verified"`
	Deltas      struct {
		// The six deltas: start and end against each source.
		Sources       []incidentSource `json:"sources"`
		EarliestStart string           `json:"earliest_start"`
		LatestEnd     string           `json:"latest_end"`
		StartDelta    int64            `json:"earliest_start_delta_s_vs_11_05_41"`
		StartDeltaCF  int64            `json:"earliest_start_delta_s_vs_11_05_00"`
		EndDeltaA     int64            `json:"latest_end_delta_s_vs_12_55_00"`
		EndDeltaB     int64            `json:"latest_end_delta_s_vs_13_03_00"`
		EndDeltaNear  int64            `json:"latest_end_delta_s_vs_nearer"`
		NearerEnd     string           `json:"nearer_end_source"`
	} `json:"overall"`
	Rows        []slashRow `json:"slash24s"`
	Snapshots   []snapRow  `json:"snapshots"`
	TwoHourlyS  int64      `json:"two_hourly_off_by_up_to_s"`
	TwoHourlyM  float64    `json:"two_hourly_off_by_up_to_min"`
	TwoHourlyOK bool       `json:"two_hourly_all_reflected"`
	Notes       []string   `json:"notes,omitempty"`
}

func runIncident(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	o, err := parseIncidentFlags(args)
	if err != nil {
		return err
	}
	peers, err := loadPeers(o.peersPath)
	if err != nil {
		return err
	}
	rep := &incidentReport{
		Where: "local", CPU: cpuModel(), GoVersion: runtime.Version(), GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Window: o.from.Format(time.RFC3339) + " to " + o.to.Format(time.RFC3339), PeersFile: filepath.ToSlash(o.peersPath), Peers: len(peers),
	}
	dOpts := detectOpts{dataset: o.dataset, root: o.root, collector: o.collector, peersPath: o.peersPath,
		storeDir: o.storeDir, lockPath: o.lockPath, from: o.from, to: o.to}
	src := ingest.DirSource{Root: o.root, Collector: o.collector}
	files, err := verifyInputs(ctx, src, dOpts)
	if err != nil {
		return err
	}
	rep.Inputs = len(files)
	lock, err := fetch.ReadLock(o.lockPath)
	if err != nil {
		return fmt.Errorf("incident: %w", err)
	}
	sums := lock.Checksums()

	st, err := store.NewDir(o.storeDir)
	if err != nil {
		return err
	}
	ix, ref, _, err := incidentIndex(ctx, st, src, dOpts, peers, log)
	if err != nil {
		return err
	}
	rep.Gen = ref.Gen

	day := o.from.Format("2006-01-02")
	at := func(clock string) int64 {
		t, _ := time.Parse(time.RFC3339, day+"T"+clock+"Z")
		return t.Unix()
	}
	t0, tcf, ta, tb := at(srcStart), at(srcStartCF), at(srcEndA), at(srcEndB)
	ptr := func(v int64) *int64 { return &v }
	nearer := func(e int64) int64 { // signed delta to the nearer end source
		da, db := e-ta, e-tb
		if abs64(da) <= abs64(db) {
			return da
		}
		return db
	}

	// 2. The index: AS10297 per /24 of the /21.
	var slashes []netip.Prefix
	for a := netip.MustParseAddr("205.251.192.0"); a.Compare(netip.MustParseAddr("205.251.199.255")) <= 0; {
		slashes = append(slashes, netip.PrefixFrom(a, 24))
		b := a.As4()
		b[2]++
		a = netip.AddrFrom4(b)
	}
	byPrefix := map[netip.Prefix]uint32{}
	for id := range ix.Prefixes {
		p := ix.Prefix(uint32(id)) //nolint:gosec // ids fit uint32
		if p.Bits() == 24 && hijackNet.Contains(p.Addr()) {
			byPrefix[p] = uint32(id) //nolint:gosec // ids fit uint32
		}
	}
	var earliest, latest int64
	for _, p := range slashes {
		row := slashRow{Prefix: p.String()}
		id, ok := byPrefix[p]
		if ok {
			spans := hijackSpans(ix, id)
			row.Intervals = len(spans)
			if len(spans) > 0 {
				row.Announced = true
				f, l := spans[0], spans[len(spans)-1]
				row.StartS, row.EndS = f.StartUnix, l.EndUnix
				row.Start, row.End = unixRFC(f.StartUnix), unixRFC(l.EndUnix)
				row.PeersAtStart = f.PeersAtStart
				for _, s := range spans {
					row.PeersAtChange = max(row.PeersAtChange, s.PeersMax)
				}
				row.StartDelta, row.StartDeltaCF = ptr(f.StartUnix-t0), ptr(f.StartUnix-tcf)
				row.EndDeltaA, row.EndDeltaB, row.EndDeltaNear = ptr(l.EndUnix-ta), ptr(l.EndUnix-tb), ptr(nearer(l.EndUnix))
				if earliest == 0 || f.StartUnix < earliest {
					earliest = f.StartUnix
				}
				latest = max(latest, l.EndUnix)
				if l.Open {
					rep.Notes = append(rep.Notes, p.String()+": still announced at the window end")
				}
			}
		}
		rep.Rows = append(rep.Rows, row)
	}
	if earliest == 0 {
		return errors.New("incident: AS10297 is announced for no /24 of 205.251.192.0/21 in the index")
	}
	d := &rep.Deltas
	d.EarliestStart, d.LatestEnd = unixRFC(earliest), unixRFC(latest)
	d.StartDelta, d.StartDeltaCF, d.EndDeltaA, d.EndDeltaB, d.EndDeltaNear = earliest-t0, earliest-tcf, latest-ta, latest-tb, nearer(latest)
	for _, s := range incidentSources() {
		s.StartDelta, s.EndDelta = earliest-at(s.Start), latest-at(s.End)
		d.Sources = append(d.Sources, s)
	}
	d.NearerEnd = srcEndA
	if abs64(latest-tb) < abs64(latest-ta) {
		d.NearerEnd = srcEndB
	}

	// 3. RIB dumps of the window, 08:00 to 16:00 inclusive.
	all, err := src.Files(ctx, o.from.Add(-time.Nanosecond), o.to.Add(time.Nanosecond))
	if err != nil {
		return fmt.Errorf("incident: %w", err)
	}
	// Selected peers that announced AS10297 for each /24 in the update
	// files (inputs already checked against the lock).
	announcers, err := updateAnnouncers(ctx, src, all, peers, o.from, o.to)
	if err != nil {
		return err
	}
	for i := range rep.Rows {
		if p := netip.MustParsePrefix(rep.Rows[i].Prefix); rep.Rows[i].Announced {
			rep.Rows[i].PeersUpdates = len(announcers[p])
		}
	}
	for _, f := range all {
		if f.Kind != ingest.KindRIB {
			continue
		}
		if _, _, err := lockedBytes(sums, o.root, path.Join(o.collector, f.Name)); err != nil {
			return err
		}
		row, err := ribSnapshot(ctx, src, f, peers, slashes)
		if err != nil {
			return err
		}
		log.Info("incident: dump", "file", f.Name, "prefixes", row.Prefixes)
		rep.Snapshots = append(rep.Snapshots, row)
	}
	// 2-hourly lag per /24: the first dump at or after the true start that
	// shows AS10297; the first dump at or after the true end that does not.
	rep.TwoHourlyOK = true
	for i := range rep.Rows {
		r := &rep.Rows[i]
		if !r.Announced {
			continue
		}
		r.Snap2hStart = firstReflect(rep.Snapshots, r.Prefix, r.StartS, true)
		r.Snap2hEnd = firstReflect(rep.Snapshots, r.Prefix, r.EndS, false)
		for _, s := range []*snapReflect{r.Snap2hStart, r.Snap2hEnd} {
			if !s.Reflect {
				rep.TwoHourlyOK = false
				continue
			}
			rep.TwoHourlyS = max(rep.TwoHourlyS, s.LagS)
		}
	}
	rep.TwoHourlyM = float64(rep.TwoHourlyS) / 60

	// 4. CAIDA.
	cfiles, err := filepath.Glob(filepath.Join(o.root, "caida", "routeviews-rv2-"+strings.ReplaceAll(day, "-", "")+"-*.pfx2as.gz"))
	if err != nil {
		return fmt.Errorf("incident: %w", err)
	}
	slices.Sort(cfiles)
	if len(cfiles) == 0 {
		rep.Notes = append(rep.Notes, "CAIDA prefix2as file for the day: not obtained")
	}
	for _, f := range cfiles {
		b, _, err := lockedBytes(sums, o.root, path.Join("caida", filepath.Base(f)))
		if err != nil {
			return err
		}
		row, err := caidaSnapshot(ctx, filepath.Base(f), b, slashes)
		if err != nil {
			return err
		}
		rep.Snapshots = append(rep.Snapshots, row)
	}

	// 5. Reports.
	rawDir := filepath.Join(o.out, "raw", "incident")
	if err := os.MkdirAll(rawDir, 0o755); err != nil { //nolint:gosec // results are public
		return fmt.Errorf("incident: %w", err)
	}
	jb, err := json.MarshalIndent(rep, "", " ")
	if err != nil {
		return fmt.Errorf("incident: %w", err)
	}
	raw := filepath.Join(rawDir, fmt.Sprintf("incident-%s-local.json", day))
	if err := os.WriteFile(raw, append(jb, '\n'), 0o644); err != nil { //nolint:gosec // results are public
		return fmt.Errorf("incident: %w", err)
	}
	md := filepath.Join(o.out, "incident.md")
	if err := os.WriteFile(md, []byte(renderIncident(rep, raw, day)), 0o644); err != nil { //nolint:gosec // results are public
		return fmt.Errorf("incident: %w", err)
	}
	_, err = fmt.Fprintf(stdout, "incident: start %s (%+d s vs %s), end %s (%+d s vs %s, %+d s vs %s); 2-hourly off by up to %.1f min\nwrote %s, %s\n",
		d.EarliestStart, d.StartDelta, srcStart, d.LatestEnd, d.EndDeltaA, srcEndA, d.EndDeltaB, srcEndB, rep.TwoHourlyM, raw, md)
	return err
}

// updateAnnouncers returns, per /24 of the hijacked /21, the selected peers
// that announced it with origin AS10297 in the update files of [from, to).
func updateAnnouncers(ctx context.Context, src ingest.DirSource, files []ingest.FileRef, peers []mrt.PeerKey, from, to time.Time) (map[netip.Prefix]map[mrt.PeerKey]bool, error) {
	sel := make(map[mrt.PeerKey]bool, len(peers))
	for _, p := range peers {
		sel[p] = true
	}
	out := map[netip.Prefix]map[mrt.PeerKey]bool{}
	for _, f := range files {
		if f.Kind == ingest.KindRIB {
			continue
		}
		rc, err := src.Open(ctx, f)
		if err != nil {
			return nil, fmt.Errorf("incident: %w", err)
		}
		_, err = mrt.ReadUpdates(ctx, rc, func(u mrt.Update) error {
			t := int64(u.T)
			if u.Withdraw || u.Origin != hijackOrigin || !sel[u.Peer] || t < from.Unix() || t >= to.Unix() ||
				u.Prefix.Bits() != 24 || !hijackNet.Contains(u.Prefix.Addr()) {
				return nil
			}
			if out[u.Prefix] == nil {
				out[u.Prefix] = map[mrt.PeerKey]bool{}
			}
			out[u.Prefix][u.Peer] = true
			return nil
		}, nil)
		_ = rc.Close() // read-only
		if err != nil {
			return nil, fmt.Errorf("incident: %s: %w", f.Name, err)
		}
	}
	return out, nil
}

func abs64(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}

// hijackSpans returns the maximal runs of events of prefix id whose set
// contains AS10297, with the peers_seen of the run.
func hijackSpans(ix *index.Index, id uint32) []hijackSpan {
	var out []hijackSpan
	in := false
	var cur hijackSpan
	for k := ix.Off[id]; k < ix.Off[id+1]; k++ {
		e := ix.Ev[k]
		t := ix.Base + int64(e.T)
		has := slices.Contains(ix.ASNs[ix.SetOff[e.Set]:ix.SetOff[e.Set+1]], hijackOrigin)
		switch {
		case has && !in:
			in = true
			cur = hijackSpan{StartUnix: t, PeersAtStart: int(ix.PeersSeen[k]), PeersMax: int(ix.PeersSeen[k])}
		case has && in:
			cur.PeersMax = max(cur.PeersMax, int(ix.PeersSeen[k]))
		case !has && in:
			in = false
			cur.EndUnix = t
			out = append(out, cur)
		}
	}
	if in {
		cur.EndUnix, cur.Open = ix.End, true
		out = append(out, cur)
	}
	return out
}

// ribSnapshot reads one dump into the selected peers' snapshot and answers
// the /24s by LPM; it also records what any peer of the dump carried for the
// prefixes inside or covering the /21.
func ribSnapshot(ctx context.Context, src ingest.DirSource, f ingest.FileRef, peers []mrt.PeerKey, slashes []netip.Prefix) (snapRow, error) {
	row := snapRow{Kind: "rib", Name: f.Name, At: f.Start.UTC().Format(time.RFC3339), AtUnix: f.Start.Unix(),
		Cells: map[string]snapCell{}, AllPeers: map[string]snapCell{}, PeersAll: map[string]int{}, Exact: map[string]bool{}}
	rc, err := src.Open(ctx, f)
	if err != nil {
		return row, fmt.Errorf("incident: %w", err)
	}
	defer func() { _ = rc.Close() }() // read-only
	sb := baseline.NewSnapshotBuilder(peers)
	// prefix -> origin -> peers, for the prefixes that cover or lie in the /21.
	all := map[netip.Prefix]map[uint32]map[mrt.PeerKey]bool{}
	_, err = mrt.ReadRIB(ctx, rc, func(e mrt.RIBEntry) error {
		sb.Add(e)
		if e.Origin != 0 && e.Prefix.Addr().Is4() && (e.Prefix.Overlaps(hijackNet)) {
			p := e.Prefix.Masked()
			if all[p] == nil {
				all[p] = map[uint32]map[mrt.PeerKey]bool{}
			}
			if all[p][e.Origin] == nil {
				all[p][e.Origin] = map[mrt.PeerKey]bool{}
			}
			all[p][e.Origin][e.Peer] = true
		}
		return nil
	})
	if err != nil {
		return row, fmt.Errorf("incident: %s: %w", f.Name, err)
	}
	in := reduce.NewInterner()
	ps, ss := sb.Table(in)
	snap := baseline.SnapshotFromTable(f.Start.Unix(), ps, ss)
	row.Prefixes = snap.Len()
	sets := make([][]uint32, in.Len())
	for i := range sets {
		sets[i] = in.Set(uint32(i)) //nolint:gosec // set ids are uint32
	}
	series := baseline.NewSeries([]*baseline.Snapshot{snap}, baseline.TwoHourly, sets)
	for _, p := range slashes {
		ip := p.Addr().Next()
		ans, err := series.Lookup(ip, f.Start.Unix())
		if err != nil {
			return row, fmt.Errorf("incident: %w", err)
		}
		c := snapCell{Origins: []uint32{}}
		if ans.Found {
			c.Matched = ans.Prefix.String()
			c.Origins = slices.Clone(series.Origins(ans.Set))
			c.Hijack = slices.Contains(c.Origins, hijackOrigin)
		}
		row.Cells[p.String()] = c
		// All peers: the longest prefix equal to or covering p.
		ac := snapCell{Origins: []uint32{}}
		for bits := 24; bits >= 0; bits-- {
			q := netip.PrefixFrom(p.Addr(), bits).Masked()
			if m, ok := all[q]; ok {
				ac.Matched = q.String()
				for o := range m {
					ac.Origins = append(ac.Origins, o)
				}
				slices.Sort(ac.Origins)
				ac.Hijack = len(m[hijackOrigin]) > 0
				row.PeersAll[p.String()] = len(m[hijackOrigin])
				break
			}
		}
		row.AllPeers[p.String()] = ac
		_, exact := all[p]
		row.Exact[p.String()] = exact
	}
	return row, nil
}

var caidaName = regexp.MustCompile(`^routeviews-rv2-(\d{8})-(\d{4})\.pfx2as\.gz$`)

// caidaSnapshot parses a prefix2as file (prefix, length, origin; origins
// joined by "_" for an AS set or "," for multiple origins) and answers the
// /24s. The snapshot time is the file name's.
func caidaSnapshot(ctx context.Context, name string, gz []byte, slashes []netip.Prefix) (snapRow, error) {
	m := caidaName.FindStringSubmatch(name)
	if m == nil {
		return snapRow{}, fmt.Errorf("incident: CAIDA file name %q does not match routeviews-rv2-YYYYMMDD-HHMM.pfx2as.gz", name)
	}
	at, err := time.Parse("200601021504", m[1]+m[2])
	if err != nil {
		return snapRow{}, fmt.Errorf("incident: %s: %w", name, err)
	}
	row := snapRow{Kind: "caida", Name: name, At: at.UTC().Format(time.RFC3339), AtUnix: at.Unix(), Cells: map[string]snapCell{}, Exact: map[string]bool{},
		Note: "snapshot time is the file name's (UTC); origin fields split on '_' (AS set) and ',' (multiple origins)"}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return row, fmt.Errorf("incident: %s: %w", name, err)
	}
	table := map[netip.Prefix][]uint32{}
	err = eachLineRaw(ctx, zr, func(line string) error {
		f := strings.Fields(line)
		if len(f) != 3 {
			return fmt.Errorf("incident: %s: bad line %q", name, line)
		}
		bits, err := strconv.Atoi(f[1])
		if err != nil {
			return fmt.Errorf("incident: %s: bad length in %q", name, line)
		}
		a, err := netip.ParseAddr(f[0])
		if err != nil {
			return fmt.Errorf("incident: %s: %w", name, err)
		}
		p, err := a.Prefix(bits)
		if err != nil {
			return fmt.Errorf("incident: %s: %w", name, err)
		}
		var origins []uint32
		for _, s := range strings.FieldsFunc(f[2], func(r rune) bool { return r == '_' || r == ',' }) {
			v, err := strconv.ParseUint(s, 10, 32)
			if err != nil {
				return fmt.Errorf("incident: %s: bad origin in %q", name, line)
			}
			origins = append(origins, uint32(v))
		}
		if a.Is4() {
			table[p] = origins
		}
		return nil
	})
	if err != nil {
		return row, err
	}
	row.Prefixes = len(table)
	for _, p := range slashes {
		c := snapCell{Origins: []uint32{}}
		for bits := 24; bits >= 0; bits-- {
			q := netip.PrefixFrom(p.Addr(), bits).Masked()
			if o, ok := table[q]; ok {
				c.Matched, c.Origins = q.String(), slices.Clone(o)
				c.Hijack = slices.Contains(o, hijackOrigin)
				break
			}
		}
		_, row.Exact[p.String()] = table[p]
		row.Cells[p.String()] = c
	}
	return row, nil
}

// firstReflect finds, among the RIB snapshots, the first at or after t whose
// cell for prefix has AS10297 (wantHijack) or lacks it.
func firstReflect(snaps []snapRow, prefix string, t int64, wantHijack bool) *snapReflect {
	for _, s := range snaps {
		if s.Kind != "rib" || s.AtUnix < t {
			continue
		}
		if s.Cells[prefix].Hijack == wantHijack {
			return &snapReflect{Dump: s.Name, At: s.At, LagS: s.AtUnix - t, Reflect: true}
		}
	}
	return &snapReflect{}
}

func signed(s int64) string { return fmt.Sprintf("%+d", s) }

func renderIncident(rep *incidentReport, raw, day string) string {
	var w strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&w, format, a...) }
	d := rep.Deltas
	p("# Incident timing: the 2018-04-24 Route 53 hijack\n\n")
	p("local · %s · %s · route-views2 · %d peers (`%s`) · index generation %d\n\n", rep.CPU, rep.Window, rep.Peers, rep.PeersFile, rep.Gen)
	p("Generated by `go run ./cmd/rrtool incident` (%s) at %s. Raw: `%s`. %d input files checked against `data/lock.json`.\n\n", rep.GoVersion, rep.GeneratedAt, filepath.ToSlash(raw), rep.Inputs)
	p("Deltas are in whole seconds, collector receive time minus the source's time (positive: the index is later). They are differences between two clocks that mean different things, not a claim of ±1 s accuracy.\n\n")

	p("## The six deltas\n\n")
	p("The index's hijack runs from %s (earliest start over the /24s: the first second at which any of the %d selected peers announced AS10297) to %s (latest end: the second the origin set stopped containing AS10297). Each source gives a start and an end; each delta is linked to the source it is measured against.\n\n",
		clockOf(d.EarliestStart), rep.Peers, clockOf(d.LatestEnd))
	p("| source | its start (UTC) | index start − source start | its end (UTC) | index end − source end |\n| --- | --- | --- | --- | --- |\n")
	for _, s := range d.Sources {
		p("| [%s](%s) | %s | **%s s** | %s | **%s s** |\n", s.Name, s.URL, s.Start, signed(s.StartDelta), s.End, signed(s.EndDelta))
	}
	p("\nThe Internet Society gives the end as \"around 12:55\"; it is taken as 12:55:00. The two published ends are 8 min apart, so no single end delta is small against both; against the nearer end (%s) it is **%s s**. Where each time was read, with archived copies, is under Sources.\n\n", d.NearerEnd, signed(d.EndDeltaNear))

	p("## Per /24\n\n")
	p("`peers_seen` is the index's count of selected peers carrying the origin set at an origin-set change; the reducer records it only at a change, so a peer that joins later without changing the set is not counted, and it is **not** a maximum over time. The last column counts, from the update files, the selected peers that announced AS10297 for the /24 at any time in the window.\n\n")
	p("| /24 | index | peers_seen (at start / most at a set change) | selected peers that announced AS10297 (updates) | start vs %s | start vs %s | end vs %s | end vs %s |\n| --- | --- | --- | --- | --- | --- | --- | --- |\n", srcStart, srcStartCF, srcEndA, srcEndB)
	ds := func(v *int64) string {
		if v == nil {
			return ""
		}
		return signed(*v) + " s"
	}
	for _, r := range rep.Rows {
		if !r.Announced {
			p("| %s | never announced by AS10297 | | | | | | |\n", r.Prefix)
			continue
		}
		p("| %s | %s – %s | %d / %d | %d of %d | %s | %s | %s | %s |\n", r.Prefix, clockOf(r.Start), clockOf(r.End), r.PeersAtStart, r.PeersAtChange, r.PeersUpdates, rep.Peers,
			ds(r.StartDelta), ds(r.StartDeltaCF), ds(r.EndDeltaA), ds(r.EndDeltaB))
	}
	p("\n")
	for _, n := range rep.Notes {
		p("- %s\n", n)
	}

	p("\n## Snapshots\n\nFor each snapshot, the origin the baseline answers for an address in each hijacked /24 (longest prefix match; the matched prefix is in brackets; `absent` = no prefix covers it). RIB rows use the selected peers' union (`baseline.SnapshotBuilder`, the streaming form of `SnapshotFromRIB`); the second line of a RIB row is every peer of that dump.\n\n")
	var hdr []string
	for _, r := range rep.Rows {
		if r.Announced {
			hdr = append(hdr, r.Prefix)
		}
	}
	p("| snapshot | time (UTC) | %s |\n| --- | --- | %s |\n", strings.Join(hdr, " | "), strings.TrimSuffix(strings.Repeat("--- | ", len(hdr)), " | "))
	cell := func(c snapCell) string {
		if c.Matched == "" {
			return "absent"
		}
		s := asList(c.Origins) + " [" + c.Matched + "]"
		if c.Hijack {
			s = "**" + s + "**"
		}
		return s
	}
	for _, s := range rep.Snapshots {
		var sel, allp []string
		for _, h := range hdr {
			sel = append(sel, cell(s.Cells[h]))
			if s.Kind == "rib" {
				a := cell(s.AllPeers[h])
				if n := s.PeersAll[h]; n > 0 {
					a += fmt.Sprintf(" (%d peers)", n)
				}
				allp = append(allp, a)
			}
		}
		label := s.Name
		if s.Kind == "caida" {
			label += " (daily; time from the file name)"
		}
		if s.Kind == "caida" {
			p("| %s | %s | %s |\n", label, clockOf(s.At), strings.Join(sel, " | "))
			continue
		}
		p("| %s, selected peers | %s | %s |\n", label, clockOf(s.At), strings.Join(sel, " | "))
		if s.Kind == "rib" {
			p("| %s, all peers | %s | %s |\n", label, clockOf(s.At), strings.Join(allp, " | "))
		}
	}
	p("\nExact /24 present in the CAIDA file: ")
	for _, s := range rep.Snapshots {
		if s.Kind == "caida" {
			var xs []string
			for _, h := range hdr {
				xs = append(xs, fmt.Sprintf("%s %v", h, s.Exact[h]))
			}
			p("%s: %s. ", s.Name, strings.Join(xs, ", "))
		}
	}
	p("\n\n## 2-hourly snapshots: off by up to %.1f min\n\n", rep.TwoHourlyM)
	p("Per /24, the time from the true start to the first 2-hourly dump that shows AS10297, and from the true end to the first dump that no longer shows it (selected peers). The largest of these is %d s = %.1f min", rep.TwoHourlyS, rep.TwoHourlyM)
	if !rep.TwoHourlyOK {
		p(" (**not every start and end is reflected by any dump**: that row is marked below and left out of the maximum)")
	}
	p(".\n\n| /24 | start lag | first dump showing AS10297 | end lag | first dump without it |\n| --- | --- | --- | --- | --- |\n")
	for _, r := range rep.Rows {
		if !r.Announced {
			continue
		}
		f := func(s *snapReflect) (string, string) {
			if s == nil || !s.Reflect {
				return "never", "none in the window"
			}
			return fmt.Sprintf("%d s (%.1f min)", s.LagS, float64(s.LagS)/60), clockOf(s.At)
		}
		a, b := f(r.Snap2hStart)
		c, e := f(r.Snap2hEnd)
		p("| %s | %s | %s | %s | %s |\n", r.Prefix, a, b, c, e)
	}

	p("\n## Sources\n\nEach external timestamp, the words it comes from, where it was read (on %s) and an archived copy on web.archive.org.\n\n", time.Now().UTC().Format("2006-01-02"))
	p("- **Isolario, via the Internet Society: start %s, end around 12:55.** Internet Society, “What Happened? The Amazon Route 53 BGP Hijack…”, by Aftab Siddiqui, 27 April 2018: “at 11:05:41 (UTC), Isolario recorded the first more specific /24 malicious announcements”, and both RIPE Stats and Isolario saw the prefixes “withdrawing from the routing table around 12:55 (UTC)”. The same page gives RIPE Stats' first sighting as 11:05:42. Read: %s . Archived 2018-05-02: %s .\n", srcStart, urlISOC, urlISOCArchive)
	p("- **Cloudflare: start %s, end %s.** “Between approximately 11:05:00 UTC and 12:55:00 UTC today we saw the following announcements”. Read: %s . Archived 2018-05-02: %s .\n", srcStartCF, srcEndA, urlCloudflare, urlCFArchive)
	p("- **Oracle Internet Intelligence: start %s, end %s.** A tweet by @InternetIntel, 24 April 2018 (the account of Oracle Internet Intelligence, formerly Dyn Research, at the time; neither page read here says so): “eNet (AS10297) of Columbus, OH announced the following more-specifics of Amazon routes from 11:05 to 13:03 UTC today”, listing the five /24s above. Tweet: %s . Its text was read where the Cloudflare page above embeds it; the tweet page itself was not fetched. Archived (the nearest capture is from 2021-08-09): %s .\n", srcStartOr, srcEndB, urlOracle, urlOracleArchive)
	p("- CAIDA RouteViews prefix2as, `%s`, https://publicdata.caida.org/datasets/routing/routeviews-prefix2as/2018/04/ (locked in `data/lock.json`, SHA-256 checked).\n", func() string {
		for _, s := range rep.Snapshots {
			if s.Kind == "caida" {
				return s.Name
			}
		}
		return "not obtained"
	}())
	p("- RouteViews route-views2 (University of Oregon, CC BY 4.0): the 32 update files and the RIB dumps of %s, https://archive.routeviews.org/route-views2/bgpdata/2018.04/ .\n", day)
	p("- The sources do not agree with each other: start 11:05:41 (Isolario) against about 11:05 (Cloudflare, Oracle); end about 12:55 (Cloudflare, Isolario) against 13:03 (Oracle). One delta against all three is not possible, so the six-delta table gives the start and the end against each.\n")
	return w.String()
}
