package main

// Checks of a published segment against raw RouteViews data.
//
//	rrtool oracle -day 2026-11-07 -segment-dir data/store -prefix prod
//	rrtool ribcheck -rib data/raw/route-views2/2026.12/RIBS/rib.20261204.2200.bz2 -segment-dir data/store -prefix prod
//
// oracle -segment-dir reduces one raw day on its own (from that day's first
// table dump, with no state carried from earlier days and none of the ingest
// pipeline, merge or segment format) and asks the segment the same queries;
// see segmentAgrees for what is compared.
//
// ribcheck uses no reducer code at all: it reads one raw table dump with the
// MRT parser, unions the origins each listed peer has for each IPv4 prefix,
// and compares that with the origin set each prefix has in the segment at the
// dump's timestamp, in both directions.

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/bench"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/manifest"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/segment"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

// loadSegmentDir loads and validates the current generation of a directory
// store, checking the segment's CRC-32C against the manifest.
func loadSegmentDir(ctx context.Context, dir, prefix string) (*index.Index, error) {
	st, err := store.NewDir(dir)
	if err != nil {
		return nil, err
	}
	m, _, err := manifest.Read(ctx, st, manifest.Name(prefix))
	if err != nil {
		return nil, err
	}
	if m.Current.Gen == 0 {
		return nil, fmt.Errorf("no generation under %q in %s", prefix, dir)
	}
	b, err := readChecked(ctx, st, m.Current.Segment, m.Current.SegmentCRC)
	if err != nil {
		return nil, err
	}
	ix, _, err := segment.Load(ctx, bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return nil, err
	}
	if err := ix.Validate(); err != nil {
		return nil, err
	}
	return ix, nil
}

// setAt is prefix id's origin set at Unix second t (0: not announced).
func setAt(ix *index.Index, id uint32, t int64) uint32 {
	ev := ix.Ev[ix.Off[id]:ix.Off[id+1]]
	k, _ := slices.BinarySearchFunc(ev, t-ix.Base, func(e index.Event, r int64) int {
		if int64(e.T) <= r {
			return -1
		}
		return 1
	})
	if k == 0 {
		return 0
	}
	return ev[k-1].Set
}

func origins(ix *index.Index, s uint32) []uint32 { return ix.ASNs[ix.SetOff[s]:ix.SetOff[s+1]] }

// segmentAgrees compares the segment's answer r with the one-day oracle's a
// for a query inside [dayStart, dayEnd). The one-day reduction starts from
// that day's first table dump, so it cannot know when an announcement
// already present then began, nor how long one still present at the day's
// end lasts. Compared: Found, Prefix and the origins always; Since and
// PeersSeen when the oracle's interval began inside the day (after its first
// dump); Until when it ended inside the day. Otherwise the segment's interval
// must cover the oracle's.
func segmentAgrees(r index.Result, a oracle.Answer, aOrigins []uint32, dayStart, dayEnd int64) bool {
	if r.Found != a.Found {
		return false
	}
	if !a.Found {
		return true
	}
	if r.Prefix != a.Prefix || !slices.Equal(r.Origins, aOrigins) {
		return false
	}
	if a.Since > dayStart {
		if r.Since != a.Since || r.PeersSeen != a.PeersSeen {
			return false
		}
	} else if r.Since > a.Since {
		return false
	}
	if a.End < dayEnd {
		return r.Until == a.End
	}
	return r.Until >= a.End
}

// checkSegmentDay answers the day's queries with the segment and writes
// <out>/raw/oracle/<day>-segment-local.txt.
func checkSegmentDay(ctx context.Context, o oracleOpts, qs []oracle.Query, want []oracle.Answer, sets [][]uint32, dayStart, dayEnd int64, cpu string, stdout io.Writer, log *slog.Logger) error {
	ix, err := loadSegmentDir(ctx, o.segmentDir, o.prefix)
	if err != nil {
		return fmt.Errorf("oracle: segment: %w", err)
	}
	log.Info("segment loaded", "gen", ix.Gen, "events", len(ix.Ev), "prefixes", len(ix.Prefixes),
		"window", time.Unix(ix.Base, 0).UTC().Format(time.RFC3339)+".."+time.Unix(ix.End, 0).UTC().Format(time.RFC3339))
	if dayStart < ix.Base || dayEnd > ix.End {
		return fmt.Errorf("oracle: day %s is not inside the segment's window", o.reduce.day)
	}
	bad, notFound, origin, timing := 0, 0, 0, 0
	causes := make(map[string]int)
	var details bytes.Buffer
	for i, q := range qs {
		r, err := ix.Lookup(q.IP, q.T)
		a := want[i]
		if err == nil && segmentAgrees(r, a, sets[a.Set], dayStart, dayEnd) {
			continue
		}
		bad++
		switch {
		case err != nil || r.Found != a.Found:
			notFound++
		case r.Prefix != a.Prefix || !slices.Equal(r.Origins, sets[a.Set]):
			origin++
		default:
			timing++
		}
		cause := diffCause(q.T, r, a, dayStart)
		causes[cause]++
		fmt.Fprintf(&details, "%s\t%s\t%s\tsegment %s %v [%s, %s) peers %d\toracle %s %v [%s, %s) peers %d\n",
			cause, q.IP, hhmmss(q.T), r.Prefix, r.Origins, hhmmss(r.Since), hhmmss(r.Until), r.PeersSeen,
			a.Prefix, sets[a.Set], hhmmss(a.Since), hhmmss(a.End), a.PeersSeen)
		if bad <= 10 {
			if _, err := fmt.Fprintf(stdout, "differs: %s at %s: segment %+v, one-day oracle %+v origins %v\n",
				q.IP, time.Unix(q.T, 0).UTC().Format(time.RFC3339), r, a, sets[a.Set]); err != nil {
				return fmt.Errorf("oracle: %w", err)
			}
		}
	}
	var causeList []string
	for _, c := range []string{causeInitDump, causeDump, causeFileSeal, causeOther} {
		if causes[c] > 0 {
			causeList = append(causeList, fmt.Sprintf("%s %d", c, causes[c]))
		}
	}
	line := bench.Header() + "\n" + fmt.Sprintf("local · %s · day=%s · align=%s · segment gen=%d E=%d P=%d window=%s..%s · n=%d · seed=%d · differ=%d (found %d, prefix/origins %d, since/until/peers %d; causes: %s) · agreement=%.6f\n",
		cpu, o.reduce.day, o.align, ix.Gen, len(ix.Ev), len(ix.Prefixes),
		time.Unix(ix.Base, 0).UTC().Format(time.RFC3339), time.Unix(ix.End, 0).UTC().Format(time.RFC3339),
		len(qs), o.seed, bad, notFound, origin, timing, strings.Join(causeList, ", "), 1-float64(bad)/float64(len(qs)))
	if _, err := io.WriteString(stdout, line); err != nil {
		return fmt.Errorf("oracle: %w", err)
	}
	dir := filepath.Join(o.reduce.out, "raw", "oracle")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("oracle: %w", err)
	}
	base := o.reduce.day + "-segment-" + o.align
	if err := os.WriteFile(filepath.Join(dir, base+"-local.txt"), []byte(line), 0o644); err != nil { //nolint:gosec // committed evidence
		return fmt.Errorf("oracle: %w", err)
	}
	hdr := "# cause\tquery ip\tquery time (UTC)\tsegment answer\tone-day oracle answer\n"
	if err := os.WriteFile(filepath.Join(dir, base+"-diffs-local.txt"), append([]byte(hdr), details.Bytes()...), 0o644); err != nil { //nolint:gosec // committed evidence
		return fmt.Errorf("oracle: %w", err)
	}
	if bad > 0 {
		return fmt.Errorf("oracle: %d of %d answers differ from the one-day reduction", bad, len(qs))
	}
	return nil
}

// Causes of a difference between the segment and the one-day reduction.
const (
	causeInitDump = "init-dump"  // within 30 s after the day's first dump: the previous day's last file spills past it
	causeDump     = "dump-align" // within 30 s after a later dump: where the dump goes among the spilled records
	causeFileSeal = "file-seal"  // a time 0-2 s after a 15-minute file boundary: the second sealed there
	causeOther    = "other"
)

// diffCause classifies a difference by the times involved: the query's and
// the four interval ends.
func diffCause(q int64, r index.Result, a oracle.Answer, dayStart int64) string {
	times := []int64{q, r.Since, r.Until, a.Since, a.End}
	after := func(x, every int64) int64 { return (x - dayStart) % every } // seconds after the last boundary
	for _, x := range times {
		if x >= dayStart && x-dayStart <= 30 && (x != dayStart || x == q) {
			return causeInitDump
		}
	}
	for _, x := range times {
		if x > dayStart+30 && after(x, 7200) <= 30 {
			return causeDump
		}
	}
	for _, x := range times {
		if x > dayStart+30 && after(x, 900) <= 2 {
			return causeFileSeal
		}
	}
	return causeOther
}

func hhmmss(t int64) string {
	if t == 0 {
		return "-"
	}
	return time.Unix(t, 0).UTC().Format("15:04:05")
}

// ribTally is the comparison of a table dump with the segment.
type ribTally struct {
	dumpPrefixes, indexAnnounced, agree      int
	missing, extra, originsDiffer, v6Skipped int
	examples                                 []string
}

// compareRIB compares the union of the listed peers' origins per IPv4 prefix
// in the dump with ix at time t.
func compareRIB(ix *index.Index, dump map[netip.Prefix][]uint32, t int64) ribTally {
	var tl ribTally
	note := func(format string, a ...any) {
		if len(tl.examples) < 10 {
			tl.examples = append(tl.examples, fmt.Sprintf(format, a...))
		}
	}
	tl.dumpPrefixes = len(dump)
	for p, want := range dump {
		id, ok := ix.LPM.Get(p)
		s := uint32(0)
		if ok {
			s = setAt(ix, id, t)
		}
		switch {
		case s == 0:
			tl.missing++
			note("missing: %s %v in the dump, not announced in the segment", p, want)
		case !slices.Equal(origins(ix, s), want):
			tl.originsDiffer++
			note("origins: %s dump %v, segment %v", p, want, origins(ix, s))
		default:
			tl.agree++
		}
	}
	for id := range ix.Prefixes {
		s := setAt(ix, uint32(id), t) //nolint:gosec // id < MaxPrefixes
		if s == 0 {
			continue
		}
		tl.indexAnnounced++
		p := ix.Prefix(uint32(id)) //nolint:gosec // id < MaxPrefixes
		if _, ok := dump[p]; !ok {
			tl.extra++
			note("extra: %s %v announced in the segment, absent from the dump", p, origins(ix, s))
		}
	}
	return tl
}

func runRIBCheck(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	fs := flag.NewFlagSet("ribcheck", flag.ContinueOnError)
	ribPath := fs.String("rib", "", "raw table dump (.bz2), required")
	peersPath := fs.String("peers", "data/peers.json", "listed peers")
	segDir := fs.String("segment-dir", "data/store", "store root holding the segment")
	prefix := fs.String("prefix", "prod", "environment prefix")
	out := fs.String("out", "results", "results directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *ribPath == "" || fs.NArg() > 0 {
		return errors.New("ribcheck: usage: rrtool ribcheck -rib FILE [-peers F] [-segment-dir DIR] [-prefix P] [-out results]")
	}
	peers, err := loadPeers(*peersPath)
	if err != nil {
		return err
	}
	listed := make(map[mrt.PeerKey]bool, len(peers))
	for _, p := range peers {
		listed[p] = true
	}
	f, err := mrt.Open(*ribPath)
	if err != nil {
		return fmt.Errorf("ribcheck: %w", err)
	}
	defer func() { _ = f.Close() }()
	dump := make(map[netip.Prefix][]uint32)
	var dumpT uint32
	v6 := 0
	st, err := mrt.ReadRIB(ctx, f, func(e mrt.RIBEntry) error {
		dumpT = e.T
		if !listed[e.Peer] {
			return nil
		}
		if !e.Prefix.Addr().Is4() {
			v6++
			return nil
		}
		s := dump[e.Prefix]
		if k, found := slices.BinarySearch(s, e.Origin); !found {
			s = slices.Insert(s, k, e.Origin)
		}
		dump[e.Prefix] = s
		return nil
	})
	if err != nil {
		return fmt.Errorf("ribcheck: %w", err)
	}
	log.Info("dump read", "file", *ribPath, "entries", st.RIBEntries, "errors", st.Errors, "ipv4_prefixes", len(dump), "listed_peer_v6_entries", v6)
	ix, err := loadSegmentDir(ctx, *segDir, *prefix)
	if err != nil {
		return fmt.Errorf("ribcheck: %w", err)
	}
	t := int64(dumpT)
	if t < ix.Base || t >= ix.End {
		return fmt.Errorf("ribcheck: dump time %s outside the segment's window", time.Unix(t, 0).UTC().Format(time.RFC3339))
	}
	tl := compareRIB(ix, dump, t)
	tl.v6Skipped = v6
	for _, e := range tl.examples {
		if _, err := fmt.Fprintln(stdout, e); err != nil {
			return fmt.Errorf("ribcheck: %w", err)
		}
	}
	line := bench.Header() + "\n" + fmt.Sprintf("local · rib=%s at %s · listed peers=%d · decode errors=%d · dump IPv4 prefixes=%d · segment gen=%d announced at t=%d · agree=%d · missing=%d · extra=%d · origins differ=%d · agreement=%.6f · listed-peer IPv6 entries skipped=%d\n",
		filepath.Base(*ribPath), time.Unix(t, 0).UTC().Format(time.RFC3339), len(peers), st.Errors, tl.dumpPrefixes, ix.Gen,
		tl.indexAnnounced, tl.agree, tl.missing, tl.extra, tl.originsDiffer,
		float64(tl.agree)/float64(max(1, tl.dumpPrefixes+tl.extra)), tl.v6Skipped)
	if _, err := io.WriteString(stdout, line); err != nil {
		return fmt.Errorf("ribcheck: %w", err)
	}
	dir := filepath.Join(*out, "raw", "oracle")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("ribcheck: %w", err)
	}
	name := "rib-" + time.Unix(t, 0).UTC().Format("20060102-1504") + "-local.txt"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(line), 0o644); err != nil { //nolint:gosec // committed evidence
		return fmt.Errorf("ribcheck: %w", err)
	}
	return nil
}
