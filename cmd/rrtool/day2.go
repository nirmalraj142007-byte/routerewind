package main

import (
	"bufio"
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
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
)

// Fixed numbers of the Day-2 gate (blueprint R16, R17, W7).
const (
	updatesPerDay   = 96 // 15-minute files
	ribsPerDay      = 12 // 2-hourly dumps
	windowDays      = 28
	chosenPeers     = 10
	fallbackCap     = 32 // fallback: non-noisy full-feed peers, at most this many
	fullFeedPct     = 90 // full-feed: IPv4 prefixes >= 90% of the max
	noisyFactor     = 5  // noisy: updates > 5x the full-feed median
	fallbackE       = 5_000_000
	minDecodeMBps   = 20.0
	maxUpdatesBytes = 3e9     // compressed update bytes per day
	maxDownload28   = 60e9    // compressed bytes for 28 days
	jobTimeoutSec   = 30 * 60 // Cloud Run ingest job timeout
	runUpdateFiles  = 24      // update files per 6-hour ingest run
	runRIBs         = 3       // RIB dumps per 6-hour ingest run
	backfillCores   = 8
	hijackOrigin    = 10297
	mb              = 1e6
)

var hijackNet = netip.MustParsePrefix("205.251.192.0/21")

type day2Opts struct {
	root, collector, day, incFrom, incTo, out, peersPath string
	decodeFiles                                          int
	allFullFeed                                          bool
}

func parseDay2Flags(args []string) (day2Opts, error) {
	var o day2Opts
	fs := flag.NewFlagSet("day2", flag.ContinueOnError)
	fs.StringVar(&o.root, "root", "data/raw", "raw data root")
	fs.StringVar(&o.collector, "collector", "route-views2", "RouteViews collector")
	fs.StringVar(&o.day, "day", "", "day to measure, YYYY-MM-DD (UTC; required)")
	fs.StringVar(&o.incFrom, "incident-from", "2018-04-24T08:00:00Z", "incident window start (RFC 3339)")
	fs.StringVar(&o.incTo, "incident-to", "2018-04-24T16:00:00Z", "incident window end, exclusive (RFC 3339)")
	fs.StringVar(&o.out, "out", "results", "results directory")
	fs.StringVar(&o.peersPath, "peers", "data/peers.json", "where to write the chosen peers")
	fs.IntVar(&o.decodeFiles, "decode-files", 4, "update files for the single-core decode-rate measurement")
	fs.BoolVar(&o.allFullFeed, "all-full-feed", false, "only re-run the peer selection, with the fallback rule (all non-noisy full-feed peers), and write -peers; the report is left alone")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("day2: unexpected arguments: %v", fs.Args())
	}
	if o.day == "" {
		return o, errors.New("day2: -day is required")
	}
	return o, nil
}

// --- report model (also the raw JSON) ---

type peerJSON struct {
	Addr string `json:"addr"`
	ASN  uint32 `json:"asn"`
	IPv4 int    `json:"ipv4_prefixes,omitempty"`
	IPv6 int    `json:"ipv6_prefixes,omitempty"`
}

type peerStat struct {
	Addr          string `json:"addr"`
	ASN           uint32 `json:"asn"`
	IPv4          int    `json:"ipv4_prefixes"`
	IPv6          int    `json:"ipv6_prefixes"`
	Announcements int    `json:"announcements"`
	Withdrawals   int    `json:"withdrawals"`
	StateChanges  int    `json:"state_changes"`
	OriginChanges int    `json:"origin_changes"`
	FullFeed      bool   `json:"full_feed"`
	Noisy         bool   `json:"noisy"`
	Chosen        bool   `json:"chosen"`
	key           mrt.PeerKey
}

func (p *peerStat) updates() int { return p.Announcements + p.Withdrawals }

type fileRef struct {
	Name  string    `json:"name"`
	T     time.Time `json:"t"`
	Bytes int64     `json:"compressed_bytes"`
	path  string
}

type volume struct {
	UpdateFiles, UpdateFilesExpected int
	RIBFiles, RIBFilesExpected       int
	UpdatesCompressed                int64
	UpdatesDecompressed              int64
	RIBsCompressed                   int64
	RIBsDecompressed                 int64
	Missing                          []string
	FileErrors                       []string
}

type decodeRate struct {
	Files             []string
	CompressedBytes   int64
	DecompressedBytes int64
	Records           int
	Seconds           float64
	Bzip2Seconds      float64
	CompressedMBps    float64
	DecompressedMBps  float64
	RecordsPerSec     float64
	Bzip2Share        float64

	// The day's first RIB, decoded alone on one goroutine (it also seeds
	// the per-peer origins).
	RIBFile              string
	RIBCompressedBytes   int64
	RIBDecompressedBytes int64
	RIBEntries           int
	RIBSeconds           float64
	RIBCompressedMBps    float64
}

type sighting struct {
	Peer        peerJSON `json:"peer"`
	Prefix      string   `json:"prefix"`
	First, Last string
	Count       int
	ChosenMatch string `json:"chosen_match"` // "exact", "asn" or ""
}

type ribView struct {
	RIB     string              `json:"rib"`
	Missing bool                `json:"missing"`
	Origins map[string][]string `json:"origins"` // peer -> origin per prefix, in Prefixes order
}

type incident struct {
	From, To         string
	UpdateFiles      int
	Missing          []string
	Prefixes         []string
	Sightings        []sighting
	PeersSeen        int
	RIBs             []ribView
	VisibleToChosen  bool
	ChosenASNMatches int
}

type check struct {
	Name   string
	Value  string
	Pass   bool
	Detail string
}

type day2Report struct {
	Where         string
	CPU           string
	GOMAXPROCS    int
	GoVersion     string
	GeneratedAt   string
	Collector     string
	Day           string
	FirstRIB      string
	Volume        volume
	Decode        decodeRate
	Peers         []*peerStat
	MedianUpdates float64
	NoisyLimit    float64
	MaxIPv4       int
	Top10         []peerJSON
	Top10DailyE   int64
	Top10E28      int64
	Chosen        []peerJSON // the selected set (top 10, or the fallback set)
	Fallback      bool
	PeersFile     []peerJSON
	ChosenDailyE  int64
	FullDailyE    int64
	ChosenE28     int64
	FullE28       int64
	Scale         float64
	Incident      incident
	Checks        []check
}

// --- entry point ---

func runDay2(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	o, err := parseDay2Flags(args)
	if err != nil {
		return err
	}
	day, err := time.Parse("2006-01-02", o.day)
	if err != nil {
		return fmt.Errorf("day2: -day: %w", err)
	}
	incFrom, err := time.Parse(time.RFC3339, o.incFrom)
	if err != nil {
		return fmt.Errorf("day2: -incident-from: %w", err)
	}
	incTo, err := time.Parse(time.RFC3339, o.incTo)
	if err != nil {
		return fmt.Errorf("day2: -incident-to: %w", err)
	}
	incFrom, incTo = incFrom.UTC(), incTo.UTC()

	rep := &day2Report{
		Where: "local", CPU: cpuModel(), GOMAXPROCS: runtime.GOMAXPROCS(0), GoVersion: runtime.Version(),
		GeneratedAt: time.Now().UTC().Format(time.RFC3339), Collector: o.collector, Day: o.day,
	}

	updFiles, updMissing := listFiles(o.root, o.collector, "updates", "UPDATES", day, day.Add(24*time.Hour), 15*time.Minute)
	ribFiles, ribMissing := listFiles(o.root, o.collector, "rib", "RIBS", day, day.Add(24*time.Hour), 2*time.Hour)
	v := &rep.Volume
	v.UpdateFiles, v.UpdateFilesExpected = len(updFiles), updatesPerDay
	v.RIBFiles, v.RIBFilesExpected = len(ribFiles), ribsPerDay
	v.Missing = append(updMissing, ribMissing...)
	for _, f := range updFiles {
		v.UpdatesCompressed += f.Bytes
	}
	for _, f := range ribFiles {
		v.RIBsCompressed += f.Bytes
	}
	log.Info("day2 files", "updates", len(updFiles), "ribs", len(ribFiles), "missing", len(v.Missing))

	if o.allFullFeed {
		return reselectPeers(ctx, o, rep, updFiles, ribFiles, stdout, log)
	}

	// 2. Decode rate: one goroutine, nothing else running.
	n := min(o.decodeFiles, len(updFiles))
	if err := measureDecode(ctx, updFiles[:n], &rep.Decode); err != nil {
		return err
	}
	log.Info("decode rate", "compressed_MBps", rep.Decode.CompressedMBps, "bzip2_share", rep.Decode.Bzip2Share)

	// 2, 3: the day's first RIB, alone on one goroutine: RIB decode rate,
	// per-peer prefix counts and the origin seed.
	red := newReducer()
	if len(ribFiles) > 0 {
		f := ribFiles[0]
		rep.FirstRIB = f.Name
		start := time.Now()
		st, err := red.seedRIB(ctx, f)
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("day2: %w", ctx.Err())
			}
			v.FileErrors = append(v.FileErrors, fmt.Sprintf("%s: %v", f.Name, err))
		}
		d := &rep.Decode
		d.RIBFile, d.RIBCompressedBytes, d.RIBDecompressedBytes, d.RIBEntries = f.Name, f.Bytes, st.DecodedBytes, st.RIBEntries
		d.RIBSeconds = time.Since(start).Seconds()
		if d.RIBSeconds > 0 {
			d.RIBCompressedMBps = float64(f.Bytes) / mb / d.RIBSeconds
		}
		v.RIBsDecompressed += st.DecodedBytes
		log.Info("first RIB", "compressed_MBps", d.RIBCompressedMBps, "entries", st.RIBEntries)
	}

	// 1, 7: the other RIBs and the incident window, decoded in parallel.
	inc := newIncidentScan(incFrom, incTo)
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(runtime.GOMAXPROCS(0))
	fileErr := func(name string, err error) {
		mu.Lock()
		v.FileErrors = append(v.FileErrors, fmt.Sprintf("%s: %v", name, err))
		mu.Unlock()
	}
	for i, f := range ribFiles {
		if i == 0 {
			continue // decoded above
		}
		g.Go(func() error {
			st, err := drainFile(gctx, f.path)
			if err != nil {
				if gctx.Err() != nil {
					return gctx.Err()
				}
				fileErr(f.Name, err)
			}
			mu.Lock()
			v.RIBsDecompressed += st.DecodedBytes
			mu.Unlock()
			return nil
		})
	}
	inc.start(gctx, g, o.root, o.collector, fileErr)
	if err := g.Wait(); err != nil {
		return fmt.Errorf("day2: %w", err)
	}

	// 1, 3: the day's updates, decoded in parallel, reduced in file order.
	if err := red.updates(ctx, updFiles, &v.UpdatesDecompressed, fileErr); err != nil {
		return err
	}
	slices.Sort(v.FileErrors)

	// 4, 5, 6.
	selectPeers(rep, red.peers, false)
	if err := writePeers(o.peersPath, rep.PeersFile); err != nil {
		return err
	}

	// 7, 8.
	rep.Incident = inc.result(red.peers)
	rep.Checks = checks(rep)

	if err := writeReport(o.out, rep); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "wrote %s and %s\n",
		filepath.Join(o.out, "raw", "day2", "day2-"+o.day+".json"), filepath.Join(o.out, "day2-data.md"))
	return err
}

// reselectPeers re-runs only the peer selection, with the fallback rule, from
// the day's first RIB and update files. It writes the peers file and leaves
// the (signed) report and its raw numbers alone.
func reselectPeers(ctx context.Context, o day2Opts, rep *day2Report, updFiles, ribFiles []fileRef, stdout io.Writer, log *slog.Logger) error {
	if len(ribFiles) == 0 || len(updFiles) == 0 {
		return fmt.Errorf("day2: -all-full-feed needs a RIB and update files for %s under %s", o.day, o.root)
	}
	red := newReducer()
	if _, err := red.seedRIB(ctx, ribFiles[0]); err != nil {
		return fmt.Errorf("day2: %s: %w", ribFiles[0].Name, err)
	}
	fileErr := func(name string, err error) { log.Warn("update file", "file", name, "err", err) }
	if err := red.updates(ctx, updFiles, &rep.Volume.UpdatesDecompressed, fileErr); err != nil {
		return err
	}
	selectPeers(rep, red.peers, true)
	if err := writePeers(o.peersPath, rep.PeersFile); err != nil {
		return err
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "first RIB %s: %d peers; max IPv4 prefixes %d, full-feed threshold %d (%d%%)\n",
		ribFiles[0].Name, len(rep.Peers), rep.MaxIPv4, rep.MaxIPv4*fullFeedPct/100, fullFeedPct)
	var full, noisy int
	for _, p := range rep.Peers {
		if p.FullFeed {
			full++
		}
		if p.FullFeed && p.Noisy {
			noisy++
		}
	}
	fmt.Fprintf(&sb, "%d update files; full-feed peers %d; median full-feed updates %.0f, noisy limit %.0f (%dx); noisy full-feed peers %d\n",
		len(updFiles), full, rep.MedianUpdates, rep.NoisyLimit, noisyFactor, noisy)
	for _, p := range rep.Peers {
		if p.FullFeed && p.Noisy {
			fmt.Fprintf(&sb, "  noisy: %s AS%d, %d updates\n", p.Addr, p.ASN, p.updates())
		}
	}
	fmt.Fprintf(&sb, "all full-feed peers, excluding noisy, at most %d: selected %d\n", fallbackCap, len(rep.PeersFile))
	for _, p := range rep.PeersFile {
		fmt.Fprintf(&sb, "  %s AS%d\n", p.Addr, p.ASN)
	}
	fmt.Fprintf(&sb, "per-peer origin changes: %d per day, %d over %d days\n", rep.ChosenDailyE, rep.ChosenE28, windowDays)
	fmt.Fprintf(&sb, "wrote %s\n", o.peersPath)
	_, err := io.WriteString(stdout, sb.String())
	return err
}

// listFiles returns the files of one kind present in [from, to) at the
// given step, and the names of the missing ones. A plain (uncompressed)
// file is accepted when the .bz2 is absent. When a slot [t, t+step) has no
// file named for t, the earliest file stamped inside the slot is taken:
// route-views2 named files by the time each dump ran until 2008
// (updates.20080224.1607, rib.20080224.1620).
func listFiles(root, collector, kind, dir string, from, to time.Time, step time.Duration) (present []fileRef, missing []string) {
	stamped := map[string][]fileRef{} // month directory -> its files of this kind, by time
	inDir := func(base string) []fileRef {
		if fs, ok := stamped[base]; ok {
			return fs
		}
		var fs []fileRef
		entries, _ := os.ReadDir(base) // a missing directory has no files
		for _, e := range entries {
			stamp, ok := strings.CutPrefix(e.Name(), kind+".")
			if !ok || !e.Type().IsRegular() {
				continue
			}
			t, err := time.Parse("20060102.1504", strings.TrimSuffix(stamp, ".bz2"))
			if err != nil {
				continue
			}
			if fi, err := e.Info(); err == nil {
				fs = append(fs, fileRef{Name: e.Name(), T: t, Bytes: fi.Size(), path: filepath.Join(base, e.Name())})
			}
		}
		// By time; for one time, .bz2 before the plain file.
		slices.SortFunc(fs, func(a, b fileRef) int {
			if c := a.T.Compare(b.T); c != 0 {
				return c
			}
			return strings.Compare(b.Name, a.Name)
		})
		stamped[base] = fs
		return fs
	}
	for t := from; t.Before(to); t = t.Add(step) {
		name := fmt.Sprintf("%s.%s", kind, t.Format("20060102.1504"))
		base := filepath.Join(root, collector, t.Format("2006.01"), dir)
		found := false
		for _, cand := range []string{name + ".bz2", name} {
			p := filepath.Join(base, cand)
			if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() { //nolint:gosec // under the operator-supplied data root
				present = append(present, fileRef{Name: cand, T: t, Bytes: fi.Size(), path: p})
				found = true
				break
			}
		}
		if !found {
			for _, f := range inDir(base) {
				if !f.T.Before(t) && f.T.Before(t.Add(step)) {
					present = append(present, f)
					found = true
					break
				}
			}
		}
		if !found {
			missing = append(missing, name+".bz2")
		}
	}
	return present, missing
}

func drainFile(ctx context.Context, path string) (mrt.Stats, error) {
	r, err := mrt.Open(path)
	if err != nil {
		return mrt.Stats{}, err
	}
	defer func() { _ = r.Close() }() // read-only
	n, err := io.Copy(io.Discard, &ctxReader{ctx: ctx, r: r})
	return mrt.Stats{DecodedBytes: n}, err
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func measureDecode(ctx context.Context, files []fileRef, d *decodeRate) error {
	if len(files) == 0 {
		return nil
	}
	start := time.Now()
	for _, f := range files {
		if _, err := drainFile(ctx, f.path); err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
			return fmt.Errorf("day2: bzip2 pass %s: %w", f.Name, err)
		}
	}
	d.Bzip2Seconds = time.Since(start).Seconds()

	start = time.Now()
	for _, f := range files {
		r, err := mrt.Open(f.path)
		if err != nil {
			return fmt.Errorf("day2: %w", err)
		}
		st, err := mrt.ReadUpdates(ctx, r, nil, nil)
		_ = r.Close()
		if err != nil && !errors.Is(err, mrt.ErrTruncated) {
			return fmt.Errorf("day2: decode %s: %w", f.Name, err)
		}
		d.Files = append(d.Files, f.Name)
		d.CompressedBytes += f.Bytes
		d.DecompressedBytes += st.DecodedBytes
		d.Records += st.Records
	}
	d.Seconds = time.Since(start).Seconds()
	if d.Seconds > 0 {
		d.CompressedMBps = float64(d.CompressedBytes) / mb / d.Seconds
		d.DecompressedMBps = float64(d.DecompressedBytes) / mb / d.Seconds
		d.RecordsPerSec = float64(d.Records) / d.Seconds
		d.Bzip2Share = d.Bzip2Seconds / d.Seconds
	}
	return nil
}

// --- per-peer reducer ---

type reducer struct {
	peerIdx map[mrt.PeerKey]int
	peers   []*peerStat
	pfxID   map[netip.Prefix]uint32
	nextID  uint32     // next prefix id (a day has ~1.3M prefixes)
	origins [][]uint32 // per peer, by prefix id; 0 = no origin yet
}

func newReducer() *reducer {
	return &reducer{peerIdx: map[mrt.PeerKey]int{}, pfxID: map[netip.Prefix]uint32{}}
}

func (r *reducer) peer(k mrt.PeerKey) int {
	i, ok := r.peerIdx[k]
	if !ok {
		i = len(r.peers)
		r.peerIdx[k] = i
		r.peers = append(r.peers, &peerStat{Addr: k.Addr.String(), ASN: k.ASN, key: k})
		r.origins = append(r.origins, nil)
	}
	return i
}

func (r *reducer) prefix(p netip.Prefix) uint32 {
	id, ok := r.pfxID[p]
	if !ok {
		id = r.nextID
		r.nextID++
		r.pfxID[p] = id
	}
	return id
}

// swapOrigin sets the peer's origin for a prefix and returns the old one.
func (r *reducer) swapOrigin(pi int, id, origin uint32) uint32 {
	o := r.origins[pi]
	if int(id) >= len(o) {
		o = slices.Grow(o, int(id)+1-len(o))[:int(id)+1]
		r.origins[pi] = o
	}
	old := o[id]
	o[id] = origin
	return old
}

// seedRIB decodes the day's first RIB: per-peer prefix counts, and each
// peer's origin per prefix as the starting point for origin changes.
func (r *reducer) seedRIB(ctx context.Context, f fileRef) (mrt.Stats, error) {
	rc, err := mrt.Open(f.path)
	if err != nil {
		return mrt.Stats{}, err
	}
	defer func() { _ = rc.Close() }() // read-only
	return mrt.ReadRIB(ctx, rc, func(e mrt.RIBEntry) error {
		pi := r.peer(e.Peer)
		if e.Prefix.Addr().Is4() {
			r.peers[pi].IPv4++
		} else {
			r.peers[pi].IPv6++
		}
		r.swapOrigin(pi, r.prefix(e.Prefix), e.Origin)
		return nil
	})
}

// updates decodes the day's update files one at a time, in order, and counts
// each record as it is decoded: no file is ever held decoded.
func (r *reducer) updates(ctx context.Context, files []fileRef, decompressed *int64, fileErr func(string, error)) error {
	for _, f := range files {
		st, err := r.updateFile(ctx, f.path)
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("day2: updates: %w", ctx.Err())
			}
			fileErr(f.Name, err)
		}
		*decompressed += st.DecodedBytes
	}
	return nil
}

func (r *reducer) updateFile(ctx context.Context, path string) (mrt.Stats, error) {
	rc, err := mrt.Open(path)
	if err != nil {
		return mrt.Stats{}, err
	}
	defer func() { _ = rc.Close() }() // read-only
	return mrt.ReadUpdates(ctx, rc, r.update, func(s mrt.StateChange) error {
		r.peers[r.peer(s.Peer)].StateChanges++
		return nil
	})
}

// update counts one update. An origin change is an announcement whose origin
// differs from the last origin that peer had for the prefix (from the first
// RIB or an earlier announcement; withdrawals do not reset it). A first
// announcement of a prefix the peer never had counts.
func (r *reducer) update(u mrt.Update) error {
	pi := r.peer(u.Peer)
	p := r.peers[pi]
	if u.Withdraw {
		p.Withdrawals++
		return nil
	}
	p.Announcements++
	if old := r.swapOrigin(pi, r.prefix(u.Prefix), u.Origin); old != u.Origin {
		p.OriginChanges++
	}
	return nil
}

// --- 4, 5, 6: noisy peers, selection, projection ---

// selectPeers applies the peer-selection rule; forceFallback selects by the
// fallback rule whatever the top-10 projection says.
func selectPeers(rep *day2Report, peers []*peerStat, forceFallback bool) {
	for _, p := range peers {
		rep.MaxIPv4 = max(rep.MaxIPv4, p.IPv4)
	}
	var full []*peerStat
	for _, p := range peers {
		p.FullFeed = rep.MaxIPv4 > 0 && p.IPv4*100 >= rep.MaxIPv4*fullFeedPct
		if p.FullFeed {
			full = append(full, p)
		}
	}
	counts := make([]int, 0, len(full))
	for _, p := range full {
		counts = append(counts, p.updates())
	}
	rep.MedianUpdates = median(counts)
	rep.NoisyLimit = noisyFactor * rep.MedianUpdates
	for _, p := range peers {
		p.Noisy = len(full) > 0 && float64(p.updates()) > rep.NoisyLimit
	}
	byIPv4 := func(a, b *peerStat) int {
		if a.IPv4 != b.IPv4 {
			return b.IPv4 - a.IPv4
		}
		if a.ASN != b.ASN {
			return int(a.ASN) - int(b.ASN)
		}
		return a.key.Addr.Compare(b.key.Addr)
	}
	var cand []*peerStat
	for _, p := range full {
		if !p.Noisy {
			cand = append(cand, p)
		}
	}
	slices.SortFunc(cand, byIPv4)
	slices.SortFunc(peers, byIPv4)
	rep.Peers = peers

	rep.Scale = 1
	if rep.Volume.UpdateFiles > 0 {
		rep.Scale = float64(updatesPerDay) / float64(rep.Volume.UpdateFiles)
	}
	sumE := func(ps []*peerStat) (daily, e28 int64) {
		n := 0
		for _, p := range ps {
			n += p.OriginChanges
		}
		daily = int64(float64(n) * rep.Scale)
		return daily, daily * windowDays
	}
	top := cand[:min(chosenPeers, len(cand))]
	for _, p := range top {
		rep.Top10 = append(rep.Top10, peerJSON{Addr: p.Addr, ASN: p.ASN})
	}
	rep.Top10DailyE, rep.Top10E28 = sumE(top)
	rep.FullDailyE, rep.FullE28 = sumE(full)
	rep.Fallback = forceFallback || rep.Top10E28 < fallbackE

	// The selected set: the top 10, or under the fallback the non-noisy
	// full-feed peers (same order), at most fallbackCap.
	sel := top
	if rep.Fallback {
		sel = cand[:min(fallbackCap, len(cand))]
	}
	rep.ChosenDailyE, rep.ChosenE28 = sumE(sel)
	for _, p := range sel {
		p.Chosen = true
		rep.Chosen = append(rep.Chosen, peerJSON{Addr: p.Addr, ASN: p.ASN, IPv4: p.IPv4, IPv6: p.IPv6})
	}
	for _, c := range rep.Chosen {
		rep.PeersFile = append(rep.PeersFile, peerJSON{Addr: c.Addr, ASN: c.ASN})
	}
	slices.SortFunc(rep.PeersFile, func(a, b peerJSON) int {
		if a.ASN != b.ASN {
			return int(a.ASN) - int(b.ASN)
		}
		return netip.MustParseAddr(a.Addr).Compare(netip.MustParseAddr(b.Addr))
	})
	slices.SortFunc(rep.Chosen, func(a, b peerJSON) int { return strings.Compare(a.Addr, b.Addr) })
}

func median(v []int) float64 {
	if len(v) == 0 {
		return 0
	}
	s := slices.Clone(v)
	slices.Sort(s)
	m := len(s) / 2
	if len(s)%2 == 1 {
		return float64(s[m])
	}
	return float64(s[m-1]+s[m]) / 2
}

func writePeers(path string, peers []peerJSON) error {
	if peers == nil {
		peers = []peerJSON{}
	}
	b, err := json.MarshalIndent(peers, "", "  ")
	if err != nil {
		return fmt.Errorf("day2: peers: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("day2: peers: %w", err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil { //nolint:gosec // committed, non-secret file
		return fmt.Errorf("day2: peers: %w", err)
	}
	return nil
}

// --- 7: incident visibility ---

type incidentScan struct {
	from, to time.Time
	prefixes []netip.Prefix // the eight /24s of the /21 plus any other seen
	mu       sync.Mutex
	seen     map[sightKey]*sightAgg
	ribs     map[string]map[mrt.PeerKey]map[netip.Prefix]mrt.RIBEntry
	ribOrder []string
	missing  []string
	nFiles   int
}

type sightKey struct {
	peer mrt.PeerKey
	pfx  netip.Prefix
}

type sightAgg struct {
	first, last uint32
	count       int
}

func newIncidentScan(from, to time.Time) *incidentScan {
	s := &incidentScan{from: from, to: to, seen: map[sightKey]*sightAgg{},
		ribs: map[string]map[mrt.PeerKey]map[netip.Prefix]mrt.RIBEntry{}}
	base := hijackNet.Addr().As4()
	for i := range 8 {
		b := base
		b[2] += byte(i)
		s.prefixes = append(s.prefixes, netip.PrefixFrom(netip.AddrFrom4(b), 24))
	}
	return s
}

func inHijackNet(p netip.Prefix) bool {
	return p.Addr().Is4() && p.Bits() >= hijackNet.Bits() && hijackNet.Contains(p.Addr())
}

func (s *incidentScan) start(ctx context.Context, g *errgroup.Group, root, collector string, fileErr func(string, error)) {
	upd, missing := listFiles(root, collector, "updates", "UPDATES", s.from, s.to, 15*time.Minute)
	s.missing = missing
	s.nFiles = len(upd)
	for _, f := range upd {
		g.Go(func() error {
			rc, err := mrt.Open(f.path)
			if err != nil {
				fileErr(f.Name, err)
				return nil
			}
			defer func() { _ = rc.Close() }() // read-only
			_, err = mrt.ReadUpdates(ctx, rc, func(u mrt.Update) error {
				if u.Withdraw || u.Origin != hijackOrigin || !inHijackNet(u.Prefix) {
					return nil
				}
				s.mu.Lock()
				defer s.mu.Unlock()
				k := sightKey{u.Peer, u.Prefix}
				a := s.seen[k]
				if a == nil {
					a = &sightAgg{first: u.T, last: u.T}
					s.seen[k] = a
				}
				a.first, a.last = min(a.first, u.T), max(a.last, u.T)
				a.count++
				return nil
			}, nil)
			if err != nil && ctx.Err() == nil {
				fileErr(f.Name, err)
			}
			return ctx.Err()
		})
	}
	day := time.Date(s.from.Year(), s.from.Month(), s.from.Day(), 0, 0, 0, 0, time.UTC)
	for _, h := range []int{10, 12, 14} {
		t := day.Add(time.Duration(h) * time.Hour)
		ribs, _ := listFiles(root, collector, "rib", "RIBS", t, t.Add(time.Minute), time.Minute)
		name := fmt.Sprintf("rib.%s.bz2", t.Format("20060102.1504"))
		s.ribOrder = append(s.ribOrder, name)
		if len(ribs) == 0 {
			continue
		}
		f := ribs[0]
		view := map[mrt.PeerKey]map[netip.Prefix]mrt.RIBEntry{}
		s.ribs[name] = view
		g.Go(func() error {
			rc, err := mrt.Open(f.path)
			if err != nil {
				fileErr(f.Name, err)
				return nil
			}
			defer func() { _ = rc.Close() }() // read-only
			_, err = mrt.ReadRIB(ctx, rc, func(e mrt.RIBEntry) error {
				if !inHijackNet(e.Prefix) {
					return nil
				}
				m := view[e.Peer]
				if m == nil {
					m = map[netip.Prefix]mrt.RIBEntry{}
					view[e.Peer] = m
				}
				m[e.Prefix] = e
				return nil
			})
			if err != nil && ctx.Err() == nil {
				fileErr(f.Name, err)
			}
			return ctx.Err()
		})
	}
}

func (s *incidentScan) result(peers []*peerStat) incident {
	inc := incident{From: s.from.Format(time.RFC3339), To: s.to.Format(time.RFC3339),
		UpdateFiles: s.nFiles, Missing: s.missing}
	chosenKey := map[mrt.PeerKey]bool{}
	chosenASN := map[uint32]bool{}
	var chosenKeys []mrt.PeerKey
	for _, p := range peers {
		if p.Chosen {
			chosenKey[p.key] = true
			chosenASN[p.ASN] = true
			chosenKeys = append(chosenKeys, p.key)
		}
	}
	slices.SortFunc(chosenKeys, func(a, b mrt.PeerKey) int { return a.Addr.Compare(b.Addr) })

	extra := map[netip.Prefix]bool{}
	for _, p := range s.prefixes {
		extra[p] = true
	}
	peersSeen := map[mrt.PeerKey]bool{}
	asnMatches := map[mrt.PeerKey]bool{}
	for k, a := range s.seen {
		if !extra[k.pfx] {
			extra[k.pfx] = true
			s.prefixes = append(s.prefixes, k.pfx)
		}
		peersSeen[k.peer] = true
		m := ""
		switch {
		case chosenKey[k.peer]:
			m = "exact"
			inc.VisibleToChosen = true
		case chosenASN[k.peer.ASN]:
			m = "asn"
			asnMatches[k.peer] = true
		}
		inc.Sightings = append(inc.Sightings, sighting{
			Peer: peerJSON{Addr: k.peer.Addr.String(), ASN: k.peer.ASN}, Prefix: k.pfx.String(),
			First: unixUTC(a.first), Last: unixUTC(a.last), Count: a.count, ChosenMatch: m,
		})
	}
	inc.PeersSeen = len(peersSeen)
	inc.ChosenASNMatches = len(asnMatches)
	slices.SortFunc(inc.Sightings, func(a, b sighting) int {
		if c := strings.Compare(a.Prefix, b.Prefix); c != 0 {
			return c
		}
		if a.Peer.ASN != b.Peer.ASN {
			return int(a.Peer.ASN) - int(b.Peer.ASN)
		}
		return strings.Compare(a.Peer.Addr, b.Peer.Addr)
	})
	slices.SortFunc(s.prefixes, func(a, b netip.Prefix) int {
		if c := a.Addr().Compare(b.Addr()); c != 0 {
			return c
		}
		return a.Bits() - b.Bits()
	})
	for _, p := range s.prefixes {
		inc.Prefixes = append(inc.Prefixes, p.String())
	}
	for _, name := range s.ribOrder {
		view, ok := s.ribs[name]
		rv := ribView{RIB: name, Missing: !ok, Origins: map[string][]string{}}
		for _, pk := range chosenKeys {
			row := make([]string, 0, len(s.prefixes))
			for _, pfx := range s.prefixes {
				e, ok := view[pk][pfx]
				switch {
				case !ok:
					row = append(row, "absent")
				case e.ASSet:
					row = append(row, "AS_SET")
				default:
					row = append(row, fmt.Sprintf("AS%d", e.Origin))
					if e.Origin == hijackOrigin {
						inc.VisibleToChosen = true
					}
				}
			}
			rv.Origins[peerLabel(pk)] = row
		}
		inc.RIBs = append(inc.RIBs, rv)
	}
	return inc
}

func peerLabel(k mrt.PeerKey) string { return fmt.Sprintf("%s AS%d", k.Addr, k.ASN) }

func unixUTC(t uint32) string { return time.Unix(int64(t), 0).UTC().Format(time.RFC3339) }

// --- 8: checklist ---

func checks(rep *day2Report) []check {
	updDay := float64(rep.Volume.UpdatesCompressed) * rep.Scale
	ribScale := 1.0
	if rep.Volume.RIBFiles > 0 {
		ribScale = float64(ribsPerDay) / float64(rep.Volume.RIBFiles)
	}
	dl28 := (updDay + float64(rep.Volume.RIBsCompressed)*ribScale) * windowDays
	b := budget(rep)
	inc := rep.Incident
	return []check{
		{
			Name:  "Hijack (AS10297 in 205.251.192.0/21) visible to >= 1 chosen peer",
			Value: fmt.Sprintf("visible=%v; %d peers saw it in 2018; %d same-ASN (other address) matches", inc.VisibleToChosen, inc.PeersSeen, inc.ChosenASNMatches),
			Pass:  inc.VisibleToChosen,
		},
		{
			Name:  "Decode >= 20 MB/s compressed per core",
			Value: fmt.Sprintf("%.1f MB/s", rep.Decode.CompressedMBps),
			Pass:  rep.Decode.CompressedMBps >= minDecodeMBps,
		},
		{
			Name: "Budget check: one 6-hour ingest run (24 update files + 3 RIBs) on 1 core <= 30-min job timeout",
			Value: fmt.Sprintf("%.0f MB updates at %.1f MB/s + %.0f MB RIBs at %.1f MB/s = %.1f min; 28-day backfill at %d cores: %.1f h",
				b.runUpdBytes/mb, rep.Decode.CompressedMBps, b.runRIBBytes/mb, rep.Decode.RIBCompressedMBps,
				b.runSec/60, backfillCores, b.backfillSec/3600),
			Pass: b.ok && b.runSec <= jobTimeoutSec,
		},
		{
			Name:  "Compressed updates <= 3 GB/day",
			Value: fmt.Sprintf("%.2f GB/day", updDay/1e9),
			Pass:  updDay <= maxUpdatesBytes,
		},
		{
			Name:  "Projected 28-day download <= 60 GB",
			Value: fmt.Sprintf("%.1f GB", dl28/1e9),
			Pass:  dl28 <= maxDownload28,
		},
	}
}

type budgetEst struct {
	runUpdBytes, runRIBBytes float64
	runSec, backfillSec      float64
	ok                       bool // both rates measured
}

// budget turns the measured single-core rates into ingest times: one 6-hour
// run decodes 24 update files and 3 RIBs (average compressed sizes of the
// day's files); a 28-day backfill decodes 28 x (96 update files + 12 RIBs)
// spread over backfillCores cores.
func budget(rep *day2Report) budgetEst {
	v, d := rep.Volume, rep.Decode
	var b budgetEst
	if v.UpdateFiles == 0 || v.RIBFiles == 0 || d.CompressedMBps <= 0 || d.RIBCompressedMBps <= 0 {
		return b
	}
	b.ok = true
	avgUpd := float64(v.UpdatesCompressed) / float64(v.UpdateFiles)
	avgRIB := float64(v.RIBsCompressed) / float64(v.RIBFiles)
	updRate, ribRate := d.CompressedMBps*mb, d.RIBCompressedMBps*mb
	b.runUpdBytes, b.runRIBBytes = avgUpd*runUpdateFiles, avgRIB*runRIBs
	b.runSec = b.runUpdBytes/updRate + b.runRIBBytes/ribRate
	b.backfillSec = windowDays * (avgUpd*updatesPerDay/updRate + avgRIB*ribsPerDay/ribRate) / backfillCores
	return b
}

// --- output ---

func writeReport(out string, rep *day2Report) error {
	rawDir := filepath.Join(out, "raw", "day2")
	if err := os.MkdirAll(rawDir, 0o750); err != nil {
		return fmt.Errorf("day2: %w", err)
	}
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return fmt.Errorf("day2: %w", err)
	}
	if err := os.WriteFile(filepath.Join(rawDir, "day2-"+rep.Day+".json"), append(b, '\n'), 0o644); err != nil { //nolint:gosec // committed evidence
		return fmt.Errorf("day2: %w", err)
	}
	var sb strings.Builder
	renderMarkdown(&sb, rep)
	if err := os.WriteFile(filepath.Join(out, "day2-data.md"), []byte(sb.String()), 0o644); err != nil { //nolint:gosec // committed evidence
		return fmt.Errorf("day2: %w", err)
	}
	return nil
}

func gb(n int64) string { return fmt.Sprintf("%.3f GB", float64(n)/1e9) }
func pass(ok bool) string {
	if ok {
		return "PASS"
	}
	return "FAIL"
}

func renderMarkdown(w *strings.Builder, rep *day2Report) {
	p := func(format string, a ...any) { fmt.Fprintf(w, format, a...) }
	p("local · %s · GOMAXPROCS=%d\n\n", rep.CPU, rep.GOMAXPROCS)
	p("# Day-2 data report: %s, %s (UTC)\n\n", rep.Collector, rep.Day)
	p("Generated %s with `go run ./cmd/rrtool day2` (%s). Raw numbers: `results/raw/day2/day2-%s.json`. ", rep.GeneratedAt, rep.GoVersion, rep.Day)
	p("Data: RouteViews (University of Oregon), CC BY 4.0. MB and GB are 10^6 and 10^9 bytes. Times are collector receive time, whole seconds, UTC.\n\n")

	v := rep.Volume
	p("## 1. Volume\n\n")
	p("| | files present / expected | compressed | decompressed | ratio |\n| --- | --- | --- | --- | --- |\n")
	ratio := func(c, d int64) string {
		if c == 0 {
			return "-"
		}
		return fmt.Sprintf("%.1fx", float64(d)/float64(c))
	}
	p("| Updates | %d / %d | %s | %s | %s |\n", v.UpdateFiles, v.UpdateFilesExpected, gb(v.UpdatesCompressed), gb(v.UpdatesDecompressed), ratio(v.UpdatesCompressed, v.UpdatesDecompressed))
	p("| RIBs | %d / %d | %s | %s | %s |\n\n", v.RIBFiles, v.RIBFilesExpected, gb(v.RIBsCompressed), gb(v.RIBsDecompressed), ratio(v.RIBsCompressed, v.RIBsDecompressed))
	if len(v.Missing) == 0 {
		p("Files missing: none.\n\n")
	} else {
		p("Files missing (%d): %s.\n\n", len(v.Missing), strings.Join(v.Missing, ", "))
	}
	if len(v.FileErrors) > 0 {
		p("Files with decode errors (counted, decoding continued): %s.\n\n", strings.Join(v.FileErrors, "; "))
	}

	d := rep.Decode
	p("## 2. Decode rate\n\n")
	if len(d.Files) == 0 {
		p("No update files to measure.\n\n")
	} else {
		p("One goroutine, `mrt.Open` + `mrt.ReadUpdates` with no callbacks, over %d update files (%s), run before any other work.\n\n", len(d.Files), strings.Join(d.Files, ", "))
		p("| compressed MB/s | decompressed MB/s | records/s | records | seconds |\n| --- | --- | --- | --- | --- |\n")
		p("| %.1f | %.1f | %.0f | %d | %.2f |\n\n", d.CompressedMBps, d.DecompressedMBps, d.RecordsPerSec, d.Records, d.Seconds)
		p("bzip2 alone (decompress to io.Discard, same files): %.2f s, %.0f%% of the full decode time. ", d.Bzip2Seconds, 100*d.Bzip2Share)
		if d.Bzip2Share >= 0.5 {
			p("**bzip2 dominates the decode cost.**\n\n")
		} else {
			p("bzip2 does not dominate; MRT/BGP parsing is the larger share.\n\n")
		}
	}
	if d.RIBFile != "" {
		p("RIB decode, same conditions (one goroutine, `mrt.ReadRIB`, nothing else running) on %s: %.1f MB/s compressed, %.1f MB/s decompressed, %d entries in %.1f s.\n\n",
			d.RIBFile, d.RIBCompressedMBps, float64(d.RIBDecompressedBytes)/mb/max(d.RIBSeconds, 1e-9), d.RIBEntries, d.RIBSeconds)
	}

	p("## 3. Per peer\n\n")
	p("Prefix counts from the day's first RIB (%s). Update counts from all of the day's update files. ", orNone(rep.FirstRIB))
	p("An origin change is an announcement whose origin differs from that peer's previous origin for the prefix (seeded from the first RIB; a withdrawal does not reset it; a prefix the peer never had counts).\n\n")
	p("| peer | ASN | IPv4 | IPv6 | announcements | withdrawals | state changes | origin changes | full-feed | noisy | chosen |\n")
	p("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	for _, ps := range rep.Peers {
		p("| %s | %d | %d | %d | %d | %d | %d | %d | %s | %s | %s |\n", ps.Addr, ps.ASN, ps.IPv4, ps.IPv6,
			ps.Announcements, ps.Withdrawals, ps.StateChanges, ps.OriginChanges, yes(ps.FullFeed), yes(ps.Noisy), yes(ps.Chosen))
	}
	p("\n")

	p("## 4. Noisy peers\n\n")
	p("Rule: a peer is noisy when its update count (announcements + withdrawals) is more than %dx the median of full-feed peers. ", noisyFactor)
	p("Median of full-feed peers: %.0f updates, limit %.0f.\n\n", rep.MedianUpdates, rep.NoisyLimit)
	var noisy []string
	for _, ps := range rep.Peers {
		if ps.Noisy {
			noisy = append(noisy, fmt.Sprintf("%s AS%d (%d updates)", ps.Addr, ps.ASN, ps.updates()))
		}
	}
	if len(noisy) == 0 {
		p("Noisy peers: none.\n\n")
	} else {
		p("Noisy peers (%d): %s.\n\n", len(noisy), strings.Join(noisy, "; "))
	}

	p("## 5. Peer selection\n\n")
	p("Rule (written before the numbers, applied as written):\n\n")
	p("1. Full-feed = IPv4 prefix count >= %d%% of the maximum IPv4 count seen in the day's first RIB (max here: %d, threshold %d).\n", fullFeedPct, rep.MaxIPv4, (rep.MaxIPv4*fullFeedPct+99)/100)
	p("2. Drop noisy peers (section 4).\n")
	p("3. Take the %d peers with the most IPv4 prefixes; ties go to the lower ASN.\n", chosenPeers)
	p("4. Fallback: if the projected 28-day E for those 10 peers is below %d (section 6), use instead all full-feed peers excluding noisy peers, capped at %d (most IPv4 prefixes first, ties by lower ASN).\n\n", fallbackE, fallbackCap)
	if rep.Fallback {
		p("The fallback applies (top-10 projected E %d < %d). Selected (%d):\n\n", rep.Top10E28, fallbackE, len(rep.Chosen))
	} else {
		p("The fallback does not apply (top-10 projected E %d >= %d). Selected (%d):\n\n", rep.Top10E28, fallbackE, len(rep.Chosen))
	}
	var v6Peers, v4Sum, v6Sum int
	for _, c := range rep.Chosen {
		p("- %s AS%d\n", c.Addr, c.ASN)
		v4Sum += c.IPv4
		v6Sum += c.IPv6
		if c.IPv6 > 0 {
			v6Peers++
		}
	}
	p("\nIPv4 and IPv6 prefixes per selected peer in %s: ", orNone(rep.FirstRIB))
	parts := make([]string, 0, len(rep.Chosen))
	for _, c := range rep.Chosen {
		parts = append(parts, fmt.Sprintf("AS%d %d / %d", c.ASN, c.IPv4, c.IPv6))
	}
	p("%s (IPv4 / IPv6). ", strings.Join(parts, "; "))
	if v6Sum > 0 {
		p("route-views2 carries IPv6 in this RIB: %d of %d selected peers have IPv6 prefixes (%d IPv6 vs %d IPv4 entries in total).\n\n", v6Peers, len(rep.Chosen), v6Sum, v4Sum)
	} else {
		p("None of the selected peers has an IPv6 prefix in this RIB.\n\n")
	}
	p("Written to `data/peers.json` (%d peers, sorted by ASN then address).\n\n", len(rep.PeersFile))

	p("## 6. Projection\n\n")
	if rep.Scale != 1 {
		p("Daily counts are scaled by %.3f for missing update files (%d of %d present).\n\n", rep.Scale, v.UpdateFiles, v.UpdateFilesExpected)
	}
	p("| peer set | origin changes per day | x %d days |\n| --- | --- | --- |\n", windowDays)
	p("| top 10 by IPv4 prefixes (%d) | %d | %d |\n", len(rep.Top10), rep.Top10DailyE, rep.Top10E28)
	p("| selected (%d) | %d | %d |\n", len(rep.Chosen), rep.ChosenDailyE, rep.ChosenE28)
	nFull := 0
	for _, ps := range rep.Peers {
		if ps.FullFeed {
			nFull++
		}
	}
	p("| all full-feed (%d) | %d | %d |\n\n", nFull, rep.FullDailyE, rep.FullE28)
	p("The sum of per-peer origin changes is an upper bound for E: the index stores changes of the union of origins over peers, so changes seen by several peers count once there. The union-level E is measured in Phase 3.\n\n")
	p("Fallback rule: if the projected union E < %d over %d days, use all full-feed peers excluding noisy peers, capped at %d (most IPv4 prefixes first, ties by lower ASN). ", fallbackE, windowDays, fallbackCap)
	if rep.Fallback {
		p("Projected E for the top 10 is %d < %d, so **the fallback applies now**; the selected %d peers project to %d. Phase 3 measures the union E for this set.\n\n", rep.Top10E28, fallbackE, len(rep.Chosen), rep.ChosenE28)
	} else {
		p("Projected E for the top 10 is %d >= %d, so the fallback does not apply on this upper bound; Phase 3 re-checks it with the union E.\n\n", rep.Top10E28, fallbackE)
	}

	inc := rep.Incident
	p("## 7. Incident visibility\n\n")
	p("Window %s to %s: %d update files", inc.From, inc.To, inc.UpdateFiles)
	if len(inc.Missing) > 0 {
		p(" (missing: %s)", strings.Join(inc.Missing, ", "))
	}
	p(". Every announcement of a prefix inside %s with origin AS%d, first and last time seen per peer and prefix. ", hijackNet, hijackOrigin)
	p("\"chosen\" marks a peer that is one of today's chosen peers (exact = same address and ASN; asn = same ASN, different address).\n\n")
	if len(inc.Sightings) == 0 {
		p("No such announcements were seen.\n\n")
	} else {
		p("| prefix | peer | ASN | first seen | last seen | announcements | chosen |\n| --- | --- | --- | --- | --- | --- | --- |\n")
		for _, s := range inc.Sightings {
			p("| %s | %s | %d | %s | %s | %d | %s |\n", s.Prefix, s.Peer.Addr, s.Peer.ASN, s.First, s.Last, s.Count, orDash(s.ChosenMatch))
		}
		p("\n%d peers saw the AS%d announcements.\n\n", inc.PeersSeen, hijackOrigin)
	}
	p("Origin each chosen peer has in the 2018-04-24 RIBs for each prefix (exact match; \"absent\" = no entry):\n\n")
	for _, rv := range inc.RIBs {
		p("**%s**", rv.RIB)
		if rv.Missing {
			p(": file missing.\n\n")
			continue
		}
		p("\n\n| peer | %s |\n|%s\n", strings.Join(inc.Prefixes, " | "), strings.Repeat(" --- |", len(inc.Prefixes)+1))
		keys := make([]string, 0, len(rv.Origins))
		for k := range rv.Origins {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			p("| %s | %s |\n", k, strings.Join(rv.Origins[k], " | "))
		}
		if len(keys) == 0 {
			p("| (no chosen peers) |%s\n", strings.Repeat(" |", len(inc.Prefixes)))
		}
		p("\n")
	}

	p("## 8. GO/NO-GO checklist\n\n")
	p("| check | measured | result |\n| --- | --- | --- |\n")
	for _, c := range rep.Checks {
		p("| %s | %s | %s |\n", c.Name, c.Value, pass(c.Pass))
	}
	p("\nThe 28-day download counts compressed update and RIB bytes per day (scaled for missing files) x %d. ", windowDays)
	p("The budget check uses the average compressed size of the day's update files and RIBs and the single-core rates of section 2 (updates and RIBs measured separately); the backfill time is 28 x (96 update files + 12 RIBs) spread evenly over %d cores, decode only (no download, no index build).\n\n", backfillCores)
	p("DECISION: ____ (to be signed)\n")
}

func yes(b bool) string {
	if b {
		return "yes"
	}
	return ""
}

func orNone(s string) string {
	if s == "" {
		return "none present"
	}
	return s
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// cpuModel reads the CPU model name on Linux.
func cpuModel() string {
	f, err := os.Open("/proc/cpuinfo")
	if err != nil {
		return runtime.GOARCH + " (CPU model unknown)"
	}
	defer func() { _ = f.Close() }() // read-only
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), ":"); ok && strings.TrimSpace(k) == "model name" {
			return strings.TrimSpace(v)
		}
	}
	return runtime.GOARCH + " (CPU model unknown)"
}
