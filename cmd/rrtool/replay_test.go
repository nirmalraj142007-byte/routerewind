package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

// Hand-encoded MRT (RFC 6396): enough for a replay with a known answer.

func mrtRec(t uint32, typ, sub uint16, body []byte) []byte {
	b := binary.BigEndian.AppendUint32(nil, t)
	b = binary.BigEndian.AppendUint16(b, typ)
	b = binary.BigEndian.AppendUint16(b, sub)
	b = binary.BigEndian.AppendUint32(b, uint32(len(body))) //nolint:gosec // small
	return append(b, body...)
}

// asPath is an ORIGIN and a one-ASN AS_PATH attribute.
func asPath(origin uint32) []byte {
	b := []byte{0x40, 1, 1, 0, 0x40, 2, 6, 2, 1}
	return binary.BigEndian.AppendUint32(b, origin)
}

var replayPeers = []mrt.PeerKey{
	{Addr: netip.MustParseAddr("192.0.2.1"), ASN: 64501},
	{Addr: netip.MustParseAddr("192.0.2.2"), ASN: 64502},
}

type ribPath struct {
	peer   int
	origin uint32
}

// ribFile is a TABLE_DUMP_V2 dump of 10.n.0.0/16 prefixes.
func ribFile(t uint32, prefixes map[byte][]ribPath) []byte {
	// PEER_INDEX_TABLE: collector id, empty view name, peers with 4-byte ASNs.
	pit := []byte{1, 1, 1, 1, 0, 0}
	pit = binary.BigEndian.AppendUint16(pit, uint16(len(replayPeers))) //nolint:gosec // small
	for _, p := range replayPeers {
		pit = append(pit, 2)
		pit = append(pit, p.Addr.AsSlice()...) // BGP id
		pit = append(pit, p.Addr.AsSlice()...)
		pit = binary.BigEndian.AppendUint32(pit, p.ASN)
	}
	out := mrtRec(t, 13, 1, pit)
	for n := range byte(255) {
		paths, ok := prefixes[n]
		if !ok {
			continue
		}
		b := binary.BigEndian.AppendUint32(nil, uint32(n))
		b = append(b, 16, 10, n)
		b = binary.BigEndian.AppendUint16(b, uint16(len(paths))) //nolint:gosec // small
		for _, p := range paths {
			attrs := asPath(p.origin)
			b = binary.BigEndian.AppendUint16(b, uint16(p.peer)) //nolint:gosec // small
			b = binary.BigEndian.AppendUint32(b, t)
			b = binary.BigEndian.AppendUint16(b, uint16(len(attrs))) //nolint:gosec // small
			b = append(b, attrs...)
		}
		out = append(out, mrtRec(t, 13, 2, b)...)
	}
	return out
}

func bgp4mpHeader(peer int) []byte {
	b := binary.BigEndian.AppendUint32(nil, replayPeers[peer].ASN)
	b = binary.BigEndian.AppendUint32(b, 6447)
	b = append(b, 0, 0, 0, 1) // interface, AFI IPv4
	b = append(b, replayPeers[peer].Addr.AsSlice()...)
	return append(b, 192, 0, 2, 254)
}

// announce is a BGP4MP MESSAGE_AS4 announcing 10.n.0.0/16.
func announce(t uint32, peer int, n byte, origin uint32) []byte {
	attrs := append(asPath(origin), 0x40, 3, 4, 192, 0, 2, 9)
	msg := []byte(strings.Repeat("\xff", 16))
	msg = binary.BigEndian.AppendUint16(msg, uint16(19+4+len(attrs)+3)) //nolint:gosec // small
	msg = append(msg, 2, 0, 0)
	msg = binary.BigEndian.AppendUint16(msg, uint16(len(attrs))) //nolint:gosec // small
	msg = append(msg, attrs...)
	msg = append(msg, 16, 10, n)
	return mrtRec(t, 16, 4, append(bgp4mpHeader(peer), msg...))
}

// stateChange is a BGP4MP STATE_CHANGE_AS4.
func stateChange(t uint32, peer int, from, to uint16) []byte {
	b := binary.BigEndian.AppendUint16(bgp4mpHeader(peer), from)
	return mrtRec(t, 16, 5, binary.BigEndian.AppendUint16(b, to))
}

func writeFile(t *testing.T, path string, data ...[]byte) {
	t.Helper()
	var all []byte
	for _, d := range data {
		all = append(all, d...)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, all, 0o600); err != nil {
		t.Fatal(err)
	}
}

// replayTree writes a four-hour window with one disagreement of each category
// that needs no add-path record, plus one add-path pair.
//
// At 02:00: peer 0 changed state at 01:50 and the dump disagrees on 10.1/16
// ("session reset", only in dump); 10.2/16 has a new origin in the dump with no
// update ("unexplained", different origin); 10.3/16 is listed twice by peer 1
// ("add-path").
// At 04:00: the update file of 03:45 is missing, and 10.4/16 is gone from the
// dump ("coverage gap", only in replay).
func replayTree(t *testing.T) (root, lock, peers string, from, to time.Time) {
	t.Helper()
	dir := t.TempDir()
	root = filepath.Join(dir, "raw")
	month := filepath.Join(root, "route-views2", "2026.11")
	from = time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC)
	to = from.Add(4 * time.Hour)
	at := func(d time.Duration) uint32 { return uint32(from.Add(d).Unix()) } //nolint:gosec // test time
	rib := func(d time.Duration, prefixes map[byte][]ribPath) {
		writeFile(t, filepath.Join(month, "RIBS", "rib."+from.Add(d).Format("20060102.1504")), ribFile(at(d), prefixes))
	}
	rib(0, map[byte][]ribPath{2: {{1, 100}}, 3: {{1, 300}}, 4: {{1, 400}}, 5: {{0, 500}, {1, 500}}})
	rib(2*time.Hour, map[byte][]ribPath{
		1: {{0, 110}}, 2: {{1, 200}}, 3: {{1, 300}, {1, 301}}, 4: {{1, 400}}, 5: {{0, 500}, {1, 500}},
	})
	rib(4*time.Hour, map[byte][]ribPath{1: {{0, 110}}, 2: {{1, 200}}, 3: {{1, 301}}, 5: {{0, 500}, {1, 500}}, 6: {{0, 600}}})
	for d := time.Duration(0); d < 4*time.Hour; d += 15 * time.Minute {
		var recs [][]byte
		switch d {
		case 105 * time.Minute:
			recs = [][]byte{stateChange(at(110*time.Minute), 0, 1, 2)}
		case 2 * time.Hour:
			recs = [][]byte{announce(at(d+time.Minute), 0, 6, 600)}
		case 225 * time.Minute:
			continue // missing
		}
		writeFile(t, filepath.Join(month, "UPDATES", "updates."+from.Add(d).Format("20060102.1504")), recs...)
	}

	lock = filepath.Join(dir, "lock.json")
	writeFile(t, lock, []byte(`{"collector":"route-views2","windows":{"t":{"from":"2026-11-07T00:00:00Z","to":"2026-11-07T04:00:00Z"}}}`))
	var pj []peerJSON
	for _, p := range replayPeers {
		pj = append(pj, peerJSON{Addr: p.Addr.String(), ASN: p.ASN})
	}
	b, err := json.Marshal(pj)
	if err != nil {
		t.Fatal(err)
	}
	peers = filepath.Join(dir, "peers.json")
	writeFile(t, peers, b)
	return root, lock, peers, from, to
}

func TestReplayCategories(t *testing.T) {
	testutil.NoLeaks(t)
	root, _, _, from, to := replayTree(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var reports []*replayReport
	for _, workers := range []int{0, 1, 3} {
		o := replayOpts{reduce: reduceOpts{root: root, collector: "route-views2", initRIB: true, resync: true, endDump: true}, window: "t", workers: workers, from: from, to: to}
		r, err := replayWindow(context.Background(), o, replayPeers, log)
		if err != nil {
			t.Fatalf("workers=%d: %v", workers, err)
		}
		reports = append(reports, r)
	}

	r := reports[0]
	if r.DumpsCompared != 2 {
		t.Fatalf("compared %d dumps, want 2 (the one at the window's end included); skipped %v", r.DumpsCompared, r.SkippedDumps)
	}
	want := map[string]driftKinds{
		"session reset": {OnlyDump: 1},
		"add-path":      {Differ: 1},
		"coverage gap":  {OnlyState: 1},
		"unexplained":   {Differ: 1},
	}
	for _, c := range r.Categories {
		if c.driftKinds != want[c.Name] {
			t.Errorf("%s: %+v, want %+v", c.Name, c.driftKinds, want[c.Name])
		}
	}
	// 02:00: equal 10.4, 10.5 twice; three differ. 04:00: equal 10.1, 10.2,
	// 10.3, 10.5 twice and 10.6 (announced at 02:01); 10.4 is gone.
	if got, want := r.Total, (driftCounts{Equal: 9, OnlyState: 1, OnlyDump: 1, Differ: 2, Agreement: 9.0 / 13}); got != want {
		t.Errorf("total %+v, want %+v", got, want)
	}
	if r.OverallPass || r.EveryDumpPass || r.DumpsBelowTarget != 2 {
		t.Errorf("pass %v, every %v, below %d", r.OverallPass, r.EveryDumpPass, r.DumpsBelowTarget)
	}
	if len(r.Unexplained) != 1 || r.Unexplained[0].Prefix != "10.2.0.0/16" {
		t.Errorf("unexplained samples %+v", r.Unexplained)
	}
	// Decoding ahead changes nothing but the run's own description.
	for _, x := range reports[1:] {
		x.Workers, x.Wall = r.Workers, r.Wall
		if !reflect.DeepEqual(x, r) {
			t.Errorf("with decode workers: %+v\nwithout: %+v", x, r)
		}
	}
}

func TestReplayCommand(t *testing.T) {
	testutil.NoLeaks(t)
	root, lock, peers, _, _ := replayTree(t)
	out := filepath.Join(t.TempDir(), "results")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var stdout strings.Builder
	err := run(context.Background(), []string{"replay", "-window", "t", "-lock", lock, "-root", root, "-peers", peers, "-out", out, "-workers", "2"}, &stdout, log)
	if err != nil {
		t.Fatal(err)
	}
	md, err := os.ReadFile(filepath.Join(out, "replay.md")) //nolint:gosec // temp test file
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"**Overall agreement: 69.230769%**", "Target >= 99.9%: **FAIL**", "| session reset | 1 |", "| add-path | 1 |",
		"| coverage gap | 1 |", "| unexplained | 1 |", "| min |", "| median |", "| max |",
	} {
		if !strings.Contains(string(md), want) {
			t.Errorf("replay.md lacks %q:\n%s", want, md)
		}
	}
	raw, err := filepath.Glob(filepath.Join(out, "raw", "replay", "*-local.json"))
	if err != nil || len(raw) != 1 {
		t.Fatalf("raw files %v, %v", raw, err)
	}

	// A hand-written investigation beside the report is linked from the next
	// report, and left as it was.
	link := "[replay-investigation.md](replay-investigation.md)"
	if strings.Contains(string(md), link) {
		t.Errorf("replay.md links to an investigation that is not there:\n%s", md)
	}
	note := filepath.Join(out, "replay-investigation.md")
	if err := os.WriteFile(note, []byte("by hand\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = run(context.Background(), []string{"replay", "-window", "t", "-lock", lock, "-root", root, "-peers", peers, "-out", out, "-workers", "2"}, &stdout, log)
	if err != nil {
		t.Fatal(err)
	}
	md, err = os.ReadFile(filepath.Join(out, "replay.md")) //nolint:gosec // temp test file
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(md), link) {
		t.Errorf("replay.md lacks the link:\n%s", md)
	}
	if got, err := os.ReadFile(note); err != nil || string(got) != "by hand\n" { //nolint:gosec // temp test file
		t.Errorf("the investigation was changed: %q, %v", got, err)
	}
}

func TestPct(t *testing.T) {
	if got := pct(0.99999999999); got != "99.999999%" {
		t.Errorf("a disagreement read as %s", got)
	}
	if got := pct(1); got != "100.000000%" {
		t.Errorf("pct(1) = %s", got)
	}
}

func TestGapBefore(t *testing.T) {
	gaps := []index.Interval{{Start: 1000, End: 1900}}
	for at, want := range map[uint32]bool{1000: false, 1001: true, 2799: true, 2800: false} {
		if got := gapBefore(gaps, at); got != want {
			t.Errorf("gapBefore(%d) = %v", at, got)
		}
	}
}

func TestOrderedStopsEarly(t *testing.T) {
	testutil.NoLeaks(t)
	p := startOrdered(context.Background(), 100, 4, 6, func(_ context.Context, i int) int { return i })
	for i := range 10 {
		got, err := p.take(context.Background())
		if err != nil || got != i {
			t.Fatalf("take %d: %d, %v", i, got, err)
		}
	}
	p.stop()
}
