package main

// rrtool staleness: how often the B3 snapshot baselines (blueprint §10, R44,
// V9, W17) give an origin set different from the index's.
//
//	rrtool staleness -size 28d
//
//  1. The saved 28-day headline query file (seed 42, 1M queries, mix 70/20/10
//     of querygen.Generate) is answered by the index built from the saved
//     input, by B3 daily (the CAIDA median-of-the-day dump) and by B3
//     2-hourly (the latest dump at or before t), both read from the same
//     dumps and peers as the input. A query differs when the origin sets
//     differ (a miss is the empty set).
//     The shares are also given per component of the mix (70/20/10): the
//     components are recovered by regenerating the file with
//     querygen.GenerateLabelled, which must reproduce it exactly.
//  2. The same shares for queries inside the hijacked /24s of the 2018 Route
//     53 incident, at uniform seconds from each /24's first to its last
//     AS10297 second in the incident index (seeded, uniform over the five
//     /24s and their 256 addresses). There the daily lane is CAIDA's
//     published prefix2as file for the day (locked in data/lock.json), not
//     the median rule: the incident window holds 5 of the day's 12 dumps.
//  3. Writes results/staleness.md and results/raw/staleness/staleness-<size>-local.json.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/nirmalraj142007-byte/routerewind/bench"
	"github.com/nirmalraj142007-byte/routerewind/internal/baseline"
	"github.com/nirmalraj142007-byte/routerewind/internal/fetch"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/ingest"
	"github.com/nirmalraj142007-byte/routerewind/internal/manifest"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/querygen"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

type stalenessOpts struct {
	dir, out, root, collector, peersPath, incPeers, lockPath, storeDir, mix string
	days, workers, incN                                                     int
	incSeed                                                                 uint64
}

func parseStalenessFlags(args []string) (stalenessOpts, error) {
	var o stalenessOpts
	fs := flag.NewFlagSet("staleness", flag.ContinueOnError)
	fs.StringVar(&o.dir, "dir", os.Getenv(bench.EnvDir), "benchmark inputs (default $"+bench.EnvDir+", else data/bench)")
	fs.StringVar(&o.out, "out", "results", "results directory")
	fs.StringVar(&o.root, "root", "data/raw", "raw data root")
	fs.StringVar(&o.collector, "collector", "route-views2", "RouteViews collector")
	fs.StringVar(&o.peersPath, "peers", "data/peers.json", "peers of the 28-day window")
	fs.StringVar(&o.incPeers, "incident-peers", "data/peers-2018.json", "peers of the incident index")
	fs.StringVar(&o.lockPath, "lock", "data/lock.json", "lock file")
	fs.StringVar(&o.storeDir, "store", "data/store", "directory store holding the incident dataset")
	fs.StringVar(&o.mix, "mix", bench.MixHeadline, "query mix of the saved file")
	fs.IntVar(&o.workers, "workers", 3, "dumps decoded at once")
	fs.IntVar(&o.incN, "incident-n", 100_000, "queries inside the hijacked /24s")
	fs.Uint64Var(&o.incSeed, "incident-seed", bench.Seed, "seed of the incident queries")
	size := fs.String("size", "28d", "input size")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("staleness: unexpected arguments: %v", fs.Args())
	}
	if o.dir == "" {
		o.dir = "data/bench"
	}
	var err error
	if o.days, err = bench.ParseSize(*size); err != nil {
		return o, fmt.Errorf("staleness: %w", err)
	}
	return o, nil
}

type shareRow struct {
	N          int     `json:"queries"`
	DailyDiff  int     `json:"daily_differs"`
	HourlyDiff int     `json:"two_hourly_differs"`
	DailyPct   float64 `json:"daily_pct"`
	HourlyPct  float64 `json:"two_hourly_pct"`
}

func (s *shareRow) finish() {
	if s.N > 0 {
		s.DailyPct = 100 * float64(s.DailyDiff) / float64(s.N)
		s.HourlyPct = 100 * float64(s.HourlyDiff) / float64(s.N)
	}
}

type stalenessReport struct {
	Where       string `json:"where"`
	CPU         string `json:"cpu"`
	GoVersion   string `json:"go_version"`
	GeneratedAt string `json:"generated_at"`
	Size        string `json:"size"`

	Window      string   `json:"window"`
	Mix         string   `json:"mix"`
	QuerySeed   int64    `json:"query_seed"`
	Dumps       int      `json:"dumps"`
	DailyDumps  []string `json:"daily_dumps"`
	Unanswered  int      `json:"queries_before_first_dump"`
	Gaps        int      `json:"index_gaps"`
	QueryHits   int      `json:"queries_found_in_index"`
	Month       shareRow `json:"query_file"`
	MonthByDump []int    `json:"two_hourly_differs_by_dump"`
	// The same per component of the mix, in querygen.Component order.
	ByComponent []componentRow `json:"query_file_by_component"`
	// Control: the same addresses asked at the second of the dump that
	// answers them under 2-hourly, where the snapshot has no age. What
	// differs there is not staleness.
	AtDumpDiff int     `json:"control_differs_at_dump_second"`
	AtDumpPct  float64 `json:"control_differs_at_dump_second_pct"`

	IncidentWindow string   `json:"incident_window"`
	IncidentSeed   uint64   `json:"incident_seed"`
	IncidentDumps  []string `json:"incident_dumps"`
	// The daily lane of the incident queries: CAIDA's file for the day,
	// answered by the covering prefix of each /24.
	IncidentCAIDA string   `json:"incident_daily_caida_file"`
	IncidentSpans []string `json:"incident_spans"`
	Incident      shareRow `json:"incident_queries"`
	Notes         []string `json:"notes,omitempty"`
}

// componentRow is shareRow for one component of the mix, with the control.
type componentRow struct {
	Component string `json:"component"`
	shareRow
	AtDumpDiff int     `json:"control_differs_at_dump_second"`
	AtDumpPct  float64 `json:"control_differs_at_dump_second_pct"`
}

func runStaleness(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	o, err := parseStalenessFlags(args)
	if err != nil {
		return err
	}
	rep := &stalenessReport{Where: "local", CPU: cpuModel(), GoVersion: runtime.Version(),
		GeneratedAt: time.Now().UTC().Format(time.RFC3339), Size: bench.Size(o.days), Mix: o.mix}
	lock, err := fetch.ReadLock(o.lockPath)
	if err != nil {
		return fmt.Errorf("staleness: %w", err)
	}
	sums := lock.Checksums()

	if err := stalenessMonth(ctx, o, sums, rep, log); err != nil {
		return err
	}
	if err := stalenessIncident(ctx, o, sums, rep, log); err != nil {
		return err
	}
	raw := filepath.Join(o.out, "raw", "staleness")
	if err := os.MkdirAll(raw, 0o755); err != nil { //nolint:gosec // results are public
		return fmt.Errorf("staleness: %w", err)
	}
	b, err := json.MarshalIndent(rep, "", " ")
	if err != nil {
		return fmt.Errorf("staleness: %w", err)
	}
	rawFile := filepath.Join(raw, fmt.Sprintf("staleness-%s-local.json", rep.Size))
	if err := os.WriteFile(rawFile, append(b, '\n'), 0o644); err != nil { //nolint:gosec // results are public
		return fmt.Errorf("staleness: %w", err)
	}
	md := filepath.Join(o.out, "staleness.md")
	if err := os.WriteFile(md, []byte(renderStaleness(rep, rawFile)), 0o644); err != nil { //nolint:gosec // results are public
		return fmt.Errorf("staleness: %w", err)
	}
	_, err = fmt.Fprintf(stdout, "staleness: %s file: daily %.3f%%, 2-hourly %.3f%% of %d; hijacked /24s: daily %.2f%%, 2-hourly %.2f%% of %d\nwrote %s, %s\n",
		rep.Size, rep.Month.DailyPct, rep.Month.HourlyPct, rep.Month.N, rep.Incident.DailyPct, rep.Incident.HourlyPct, rep.Incident.N, rawFile, md)
	return err
}

// dumpSnapshot reads one RIB dump (checked against the lock) into the peers'
// union snapshot, interning origin sets in in.
func dumpSnapshot(ctx context.Context, src ingest.DirSource, sums map[string]fetch.Entry, root, collector string, f ingest.FileRef, peers []mrt.PeerKey, in *reduce.Interner) (*baseline.Snapshot, error) {
	if _, _, err := lockedBytes(sums, root, path.Join(collector, f.Name)); err != nil {
		return nil, err
	}
	rc, err := src.Open(ctx, f)
	if err != nil {
		return nil, fmt.Errorf("staleness: %w", err)
	}
	defer func() { _ = rc.Close() }() // read-only
	sb := baseline.NewSnapshotBuilder(peers)
	if _, err := mrt.ReadRIB(ctx, rc, func(e mrt.RIBEntry) error {
		if e.Prefix.Addr().Is4() {
			sb.Add(e)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("staleness: %s: %w", f.Name, err)
	}
	ps, ss := sb.Table(in)
	return baseline.SnapshotFromTable(f.Start.Unix(), ps, ss), nil
}

func internerSets(in *reduce.Interner) [][]uint32 {
	sets := make([][]uint32, in.Len())
	for i := range sets {
		sets[i] = in.Set(uint32(i)) //nolint:gosec // set ids are uint32
	}
	return sets
}

func stalenessMonth(ctx context.Context, o stalenessOpts, sums map[string]fetch.Entry, rep *stalenessReport, log *slog.Logger) error {
	in, err := bench.Load(o.dir, o.days)
	if err != nil {
		return fmt.Errorf("staleness: %w", err)
	}
	qs, seed, err := bench.LoadQueries(o.dir, o.mix, o.days)
	if err != nil {
		return fmt.Errorf("staleness: %w", err)
	}
	rep.QuerySeed = seed
	rep.Window = unixRFC(in.Base) + " to " + unixRFC(in.End)
	peers, err := loadPeers(o.peersPath)
	if err != nil {
		return err
	}
	ix, err := index.Build(in.Base, in.End, in.Changes, in.Sets, nil)
	if err != nil {
		return fmt.Errorf("staleness: %w", err)
	}
	rep.Gaps = len(ix.Gaps)
	// The component of each query: regenerate the file from the same index
	// and seed; it must come out identical.
	if o.mix != bench.MixHeadline {
		return fmt.Errorf("staleness: components are known only for the %s mix, not %s", bench.MixHeadline, o.mix)
	}
	regen, comp := querygen.GenerateLabelled(ix, seed, len(qs))
	if !slices.Equal(regen, qs) {
		return errors.New("staleness: querygen.GenerateLabelled does not reproduce the saved query file")
	}

	// The index's answer per query.
	want := make([][]uint32, len(qs))
	for i, q := range qs {
		r, err := ix.Lookup(q.IP, q.T)
		if err != nil {
			return fmt.Errorf("staleness: query %d (%s at %d): %w", i, q.IP, q.T, err)
		}
		if r.Found {
			want[i] = r.Origins
			rep.QueryHits++
		}
	}
	log.Info("staleness: index answered", "queries", len(qs), "found", rep.QueryHits)

	// The dumps.
	src := ingest.DirSource{Root: o.root, Collector: o.collector}
	files, err := src.Files(ctx, time.Unix(in.Base, 0).Add(-time.Nanosecond), time.Unix(in.End, 0))
	if err != nil {
		return fmt.Errorf("staleness: %w", err)
	}
	var dumps []ingest.FileRef
	for _, f := range files {
		if f.Kind == ingest.KindRIB {
			dumps = append(dumps, f)
		}
	}
	if len(dumps) == 0 || dumps[0].Start.Unix() > in.Base {
		return fmt.Errorf("staleness: the first dump is not at the window start %s", unixRFC(in.Base))
	}
	rep.Dumps = len(dumps)
	dailyAt := map[int64]bool{}
	dayDump := map[int64]int64{} // UTC day -> the chosen dump's time
	for _, d := range in.Daily {
		dailyAt[d.At] = true
		dayDump[time.Unix(d.At, 0).UTC().Truncate(24*time.Hour).Unix()] = d.At
	}
	// Queries per dump: by 2-hourly interval, and by the chosen daily dump.
	dumpAt := make([]int64, len(dumps))
	for i, d := range dumps {
		dumpAt[i] = d.Start.Unix()
	}
	byHourly := make([][]int32, len(dumps))
	byDaily := map[int64][]int32{}
	// The index's answer at the second of the query's 2-hourly dump (control).
	wantAtDump := make([][]uint32, len(qs))
	for i, q := range qs {
		k := sort.Search(len(dumpAt), func(j int) bool { return dumpAt[j] > q.T }) - 1
		if k < 0 {
			rep.Unanswered++
			continue
		}
		byHourly[k] = append(byHourly[k], int32(i)) //nolint:gosec // 1M queries
		r, err := ix.Lookup(q.IP, dumpAt[k])
		if err != nil {
			return fmt.Errorf("staleness: query %d at dump %d: %w", i, dumpAt[k], err)
		}
		if r.Found {
			wantAtDump[i] = r.Origins
		}
		day := time.Unix(q.T, 0).UTC().Truncate(24 * time.Hour).Unix()
		if at, ok := dayDump[day]; ok {
			byDaily[at] = append(byDaily[at], int32(i)) //nolint:gosec // 1M queries
		} else {
			rep.Unanswered++ // a day with no daily dump
		}
	}

	sizes := make([]baseline.DumpSize, len(dumps))
	hourlyDiff := make([]int, len(dumps))
	atDumpDiff := make([]int, len(dumps))
	// Per query (each is answered by one 2-hourly and one daily dump, so
	// every index is written by one worker only).
	qHourly, qDaily, qAtDump := make([]bool, len(qs)), make([]bool, len(qs)), make([]bool, len(qs))
	var dailyDiff atomic.Int64
	var done atomic.Int64
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(max(o.workers, 1))
	for k, f := range dumps {
		g.Go(func() error {
			intern := reduce.NewInterner()
			snap, err := dumpSnapshot(gctx, src, sums, o.root, o.collector, f, peers, intern)
			if err != nil {
				return err
			}
			sizes[k] = baseline.DumpSize{At: f.Start.Unix(), Prefixes: snap.Len()}
			series := baseline.NewSeries([]*baseline.Snapshot{snap}, baseline.TwoHourly, internerSets(intern))
			differs := func(i int32) (bool, error) {
				ans, err := series.Lookup(qs[i].IP, snap.At())
				if err != nil {
					return false, err
				}
				var got []uint32
				if ans.Found {
					got = series.Origins(ans.Set)
				}
				return !slices.Equal(got, want[i]), nil
			}
			for _, i := range byHourly[k] {
				d, err := differs(i)
				if err != nil {
					return fmt.Errorf("staleness: %w", err)
				}
				if d {
					hourlyDiff[k]++
					qHourly[i] = true
				}
				ans, err := series.Lookup(qs[i].IP, snap.At())
				if err != nil {
					return fmt.Errorf("staleness: %w", err)
				}
				var got []uint32
				if ans.Found {
					got = series.Origins(ans.Set)
				}
				if !slices.Equal(got, wantAtDump[i]) {
					atDumpDiff[k]++
					qAtDump[i] = true
				}
			}
			if dailyAt[f.Start.Unix()] {
				for _, i := range byDaily[f.Start.Unix()] {
					d, err := differs(i)
					if err != nil {
						return fmt.Errorf("staleness: %w", err)
					}
					if d {
						dailyDiff.Add(1)
						qDaily[i] = true
					}
				}
			}
			if n := done.Add(1); n%24 == 0 {
				log.Info("staleness: dumps done", "n", n, "of", len(dumps))
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	// The saved daily dumps must be what the rule picks from these dumps.
	if got := baseline.ChooseDaily(sizes); !slices.Equal(got, slices.Sorted(func(yield func(int64) bool) {
		for at := range dailyAt {
			if !yield(at) {
				return
			}
		}
	})) {
		return errors.New("staleness: the saved input's daily dumps differ from the Daily rule applied to the dumps read now")
	}
	for _, d := range in.Daily {
		rep.DailyDumps = append(rep.DailyDumps, d.Dump)
	}
	rep.MonthByDump = hourlyDiff
	rep.Month.N = len(qs) - rep.Unanswered
	for _, n := range hourlyDiff {
		rep.Month.HourlyDiff += n
	}
	rep.Month.DailyDiff = int(dailyDiff.Load())
	rep.Month.finish()
	for _, n := range atDumpDiff {
		rep.AtDumpDiff += n
	}
	if rep.Month.N > 0 {
		rep.AtDumpPct = 100 * float64(rep.AtDumpDiff) / float64(rep.Month.N)
	}
	// Per component. Queries left out above (no dump answers them) are left
	// out here too.
	unanswered := make([]bool, len(qs))
	for i, q := range qs {
		k := sort.Search(len(dumpAt), func(j int) bool { return dumpAt[j] > q.T }) - 1
		_, hasDay := dayDump[time.Unix(q.T, 0).UTC().Truncate(24*time.Hour).Unix()]
		unanswered[i] = k < 0 || !hasDay
	}
	rows := []componentRow{{Component: querygen.Announced.String()}, {Component: querygen.Nested.String()}, {Component: querygen.Churned.String()}}
	for i := range qs {
		if unanswered[i] {
			continue
		}
		r := &rows[comp[i]]
		r.N++
		if qDaily[i] {
			r.DailyDiff++
		}
		if qHourly[i] {
			r.HourlyDiff++
		}
		if qAtDump[i] {
			r.AtDumpDiff++
		}
	}
	for i := range rows {
		rows[i].finish()
		if rows[i].N > 0 {
			rows[i].AtDumpPct = 100 * float64(rows[i].AtDumpDiff) / float64(rows[i].N)
		}
	}
	rep.ByComponent = rows
	return nil
}

func stalenessIncident(ctx context.Context, o stalenessOpts, sums map[string]fetch.Entry, rep *stalenessReport, log *slog.Logger) error {
	peers, err := loadPeers(o.incPeers)
	if err != nil {
		return err
	}
	st, err := store.NewDir(o.storeDir)
	if err != nil {
		return err
	}
	m, _, err := manifest.Read(ctx, st, manifest.Name("incident"))
	if err != nil {
		return fmt.Errorf("staleness: %w", err)
	}
	if m.Current.Gen == 0 {
		return errors.New("staleness: no incident generation in the store (run rrtool detect)")
	}
	ix, err := loadRef(ctx, st, m.Current)
	if err != nil {
		return err
	}
	rep.IncidentWindow = unixRFC(ix.Base) + " to " + unixRFC(ix.End)

	// Each hijacked /24's span from the index.
	type span struct {
		p        netip.Prefix
		from, to int64
	}
	var spans []span
	for id := range ix.Prefixes {
		p := ix.Prefix(uint32(id)) //nolint:gosec // ids fit uint32
		if p.Bits() != 24 || !hijackNet.Contains(p.Addr()) {
			continue
		}
		if ss := hijackSpans(ix, uint32(id)); len(ss) > 0 { //nolint:gosec // ids fit uint32
			spans = append(spans, span{p, ss[0].StartUnix, ss[len(ss)-1].EndUnix})
		}
	}
	if len(spans) == 0 {
		return errors.New("staleness: no hijacked /24 in the incident index")
	}
	for _, s := range spans {
		rep.IncidentSpans = append(rep.IncidentSpans, fmt.Sprintf("%s %s to %s", s.p, unixRFC(s.from), unixRFC(s.to)))
	}

	// The incident dumps (08:00 to 16:00) and the two series.
	src := ingest.DirSource{Root: o.root, Collector: o.collector}
	files, err := src.Files(ctx, time.Unix(ix.Base, 0).Add(-time.Nanosecond), time.Unix(ix.End, 0).Add(time.Nanosecond))
	if err != nil {
		return fmt.Errorf("staleness: %w", err)
	}
	intern := reduce.NewInterner()
	var snaps []*baseline.Snapshot
	for _, f := range files {
		if f.Kind != ingest.KindRIB {
			continue
		}
		snap, err := dumpSnapshot(ctx, src, sums, o.root, o.collector, f, peers, intern)
		if err != nil {
			return err
		}
		snaps = append(snaps, snap)
		rep.IncidentDumps = append(rep.IncidentDumps, f.Name)
		log.Info("staleness: incident dump", "file", f.Name, "prefixes", snap.Len())
	}
	if len(snaps) == 0 {
		return errors.New("staleness: no incident dumps")
	}
	sets := internerSets(intern)
	hourly := baseline.NewSeries(snaps, baseline.TwoHourly, sets)
	// The daily lane: CAIDA's published file for the day (checked against the
	// lock), by covering prefix of each /24.
	c, _ := filepath.Glob(filepath.Join(o.root, "caida", "routeviews-rv2-20180424-*.pfx2as.gz"))
	if len(c) != 1 {
		return fmt.Errorf("staleness: want one CAIDA prefix2as file for 2018-04-24 under %s/caida, found %d", o.root, len(c))
	}
	rep.IncidentCAIDA = filepath.Base(c[0])
	b, _, err := lockedBytes(sums, o.root, path.Join("caida", rep.IncidentCAIDA))
	if err != nil {
		return err
	}
	var slashes []netip.Prefix
	for _, s := range spans {
		slashes = append(slashes, s.p)
	}
	caidaRow, err := caidaSnapshot(ctx, rep.IncidentCAIDA, b, slashes)
	if err != nil {
		return err
	}
	caida := caidaRow.Cells

	// Queries: uniform /24 of the hijacked ones, address, then second inside
	// that /24's span.
	rng := rand.New(rand.NewPCG(o.incSeed, 0)) //nolint:gosec // reproducible, not secret
	rep.IncidentSeed = o.incSeed
	for range o.incN {
		s := spans[rng.IntN(len(spans))]
		a := s.p.Addr().As4()
		a[3] = byte(rng.IntN(256)) //nolint:gosec // 0..255
		q := oracle.Query{IP: netip.AddrFrom4(a), T: s.from + rng.Int64N(s.to-s.from)}
		r, err := ix.Lookup(q.IP, q.T)
		if err != nil {
			return fmt.Errorf("staleness: %w", err)
		}
		rep.Incident.N++
		if !r.Found || !slices.Contains(r.Origins, hijackOrigin) {
			rep.Notes = append(rep.Notes, fmt.Sprintf("incident query %s at %s is not answered AS10297 by the index", q.IP, unixRFC(q.T)))
		}
		p24 := netip.PrefixFrom(q.IP, 24).Masked().String()
		if !slices.Equal(slices.Sorted(slices.Values(caida[p24].Origins)), r.Origins) {
			rep.Incident.DailyDiff++
		}
		ans, err := hourly.Lookup(q.IP, q.T)
		if err != nil {
			return fmt.Errorf("staleness: %w", err)
		}
		var got []uint32
		if ans.Found {
			got = hourly.Origins(ans.Set)
		}
		if !slices.Equal(got, r.Origins) {
			rep.Incident.HourlyDiff++
		}
	}
	rep.Incident.finish()
	if len(rep.Notes) > 10 {
		rep.Notes = append(rep.Notes[:10], fmt.Sprintf("... %d in all", len(rep.Notes)))
	}
	return nil
}

func renderStaleness(rep *stalenessReport, raw string) string {
	var w strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&w, format, a...) }
	p("# Staleness of snapshot baselines (B3)\n\n")
	p("local · %s · %s · Generated by `go run ./cmd/rrtool staleness -size %s` (%s) at %s. Raw: `%s`.\n\n", rep.CPU, rep.Size, rep.Size, rep.GoVersion, rep.GeneratedAt, filepath.ToSlash(raw))
	p("A query **differs** when the origin set a baseline answers (longest-prefix match in its snapshot; none = the empty set) is not equal to the index's answer for the same address and second. Both baselines are built from the same RIB dumps and the same peers as the index, so a difference is expected to be staleness. As a control, the same addresses asked at the second of their 2-hourly dump, where the snapshot has no age, differ in **%d of %d (%.4f%%)**", rep.AtDumpDiff, rep.Month.N, rep.AtDumpPct)
	if rep.AtDumpDiff == 0 {
		p(": at a dump's own second the index and the dump agree exactly, so every difference below comes from the snapshot's age.\n\n")
	} else {
		p(": that part is not staleness (a dump and the update-derived index disagree at the same second), and it is included in the shares below.\n\n")
	}
	p("- **B3 daily**: over the %s query file, the CAIDA prefix2as rule: per UTC day the dump whose prefix count is the median of that day's dumps (upper median); every query of the day is answered from it. Inside the hijack, CAIDA's own published file for the day.\n", rep.Size)
	p("- **B3 2-hourly**: the latest RIB dump at or before t.\n\n")

	p("## Over the saved %s query file\n\n", rep.Size)
	p("Query mix: `%s`, seed %d, %d queries (querygen.Generate, pre-registered): 70%% an address uniform inside a uniformly chosen announced prefix, 20%% inside one of the 1,000 most nested prefixes, 10%% inside one of the 1,000 prefixes with the most events; times uniform over the window %s. %d of the queries are found in the index (the rest answer \"no origin\"). %d dumps; the daily rule chose %d of them.\n\n",
		rep.Mix, rep.QuerySeed, rep.Month.N+rep.Unanswered, rep.Window, rep.QueryHits, rep.Dumps, len(rep.DailyDumps))
	p("| baseline | queries | differs from the index | share |\n| --- | --- | --- | --- |\n")
	p("| B3 daily | %d | %d | **%.4f%%** |\n| B3 2-hourly | %d | %d | **%.4f%%** |\n| control: 2-hourly dump at its own second | %d | %d | %.4f%% |\n\n",
		rep.Month.N, rep.Month.DailyDiff, rep.Month.DailyPct, rep.Month.N, rep.Month.HourlyDiff, rep.Month.HourlyPct, rep.Month.N, rep.AtDumpDiff, rep.AtDumpPct)
	if rep.Unanswered > 0 {
		p("%d queries could not be answered by a dump and are left out of both counts.\n\n", rep.Unanswered)
	}
	p("### By component of the mix\n\n")
	p("The component of each query is recovered by regenerating the saved file with `querygen.GenerateLabelled` (same index, same seed), which reproduced it exactly.\n\n")
	p("| component | queries | B3 daily differs | share | B3 2-hourly differs | share | control at the dump second | share |\n| --- | --- | --- | --- | --- | --- | --- | --- |\n")
	for _, c := range rep.ByComponent {
		p("| %s | %d | %d | **%.4f%%** | %d | **%.4f%%** | %d | %.4f%% |\n", c.Component, c.N, c.DailyDiff, c.DailyPct, c.HourlyDiff, c.HourlyPct, c.AtDumpDiff, c.AtDumpPct)
	}
	p("\n")

	p("## Inside the hijacked /24s, during the hijack\n\n")
	p("Query mix (different from the file above, and not a mix anyone would run in production): %d queries, seed %d; each picks one of the %d hijacked /24s of 205.251.192.0/21 uniformly, a uniform address of its 256, and a uniform second from that /24's first to its last second with AS10297 in the incident index (%s). The index answers AS10297 for all of them. Incident index window %s; 2-hourly dumps %s. The daily lane is CAIDA's published file for the day, `%s` (locked in `data/lock.json`; its snapshot time, from the file name, is 14:00 UTC), answered by the covering prefix of each /24; the median rule is not used here because the incident window holds only 5 of the day's 12 dumps.\n\n",
		rep.Incident.N, rep.IncidentSeed, len(rep.IncidentSpans), strings.Join(rep.IncidentSpans[:1], "; ")+", the others alike", rep.IncidentWindow, strings.Join(rep.IncidentDumps, ", "), rep.IncidentCAIDA)
	p("| baseline | queries | differs from the index | share |\n| --- | --- | --- | --- |\n")
	p("| B3 daily (CAIDA's file) | %d | %d | **%.2f%%** |\n| B3 2-hourly | %d | %d | **%.2f%%** |\n\n", rep.Incident.N, rep.Incident.DailyDiff, rep.Incident.DailyPct, rep.Incident.N, rep.Incident.HourlyDiff, rep.Incident.HourlyPct)
	p("How many minutes the 2-hourly snapshots are off at the start and end of the hijack, per /24, is in `results/incident.md` (\"2-hourly snapshots: off by up to N min\").\n\n")
	for _, n := range rep.Notes {
		p("- %s\n", n)
	}
	p("\n## What these shares are and are not\n\n")
	p("- The first table is a rate over the stated mix of the whole table over %s. It says how often a snapshot would have given a different origin for a random (address, time) of that mix. It is not the rate for any particular workload, and it is not a headline: it is a property of the data, mostly of how stable the table is.\n", rep.Size)
	p("- The second table is the rate inside the one place and hour where staleness was known to matter. It selects the queries on which a snapshot has to fail, so it says how bad the worst case is, not how common it is.\n")
	p("- Neither is an accuracy claim about the index: the index's answer is the reference here. Index vs oracle agreement is measured separately (`results/raw/oracle`).\n")
	return w.String()
}
