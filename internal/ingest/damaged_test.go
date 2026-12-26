package ingest

import (
	"bytes"
	"compress/bzip2"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/fetch"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

// testdata/updates.mrt.bz2 is 6000 synthetic updates of synthPeers from
// 06:00 of synthDay0, compressed with bzip2 -1 (100 kB blocks, so several);
// testdata/rib.mrt.bz2 is a table dump of them at 12:00.

// bzSource serves a memSource whose names in versions are bzip2 streams: the
// nth Open of such a name gets the nth version, the last one from then on. A
// nil version is a file missing upstream, an empty one a download that fails.
type bzSource struct {
	*memSource
	versions map[string][][]byte

	mu    sync.Mutex
	opens map[string]int
}

func (s *bzSource) Open(ctx context.Context, f FileRef) (io.ReadCloser, error) {
	v, ok := s.versions[f.Name]
	if !ok {
		return s.memSource.Open(ctx, f)
	}
	s.mu.Lock()
	n := s.opens[f.Name]
	s.opens[f.Name] = n + 1
	s.mu.Unlock()
	b := v[min(n, len(v)-1)]
	switch {
	case b == nil:
		return nil, fetch.ErrMissing
	case len(b) == 0:
		return nil, errDownload
	}
	return io.NopCloser(bzip2.NewReader(bytes.NewReader(b))), nil
}

const (
	bigUpdates = "2026.11/UPDATES/updates.20261107.0600.bz2"
	noonDump   = "2026.11/RIBS/rib.20261107.1200.bz2"
)

var errDownload = errors.New("503 from the archive")

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name) //nolint:gosec // fixed test files
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// damagedRun is a Full over one day: a dump at 00:00, update files every 6 h
// with the one at 06:00 served as the given versions, and, when dump is not
// nil, a second dump at 12:00 served as those.
func damagedRun(t *testing.T, big, dump [][]byte) (Result, published, *bzSource) {
	t.Helper()
	src := damagedSource(t, big, dump)
	st := newStore(t)
	res, err := Full(t.Context(), damagedConfig(), src, st, day(0), day(1))
	if err != nil {
		t.Fatalf("full: %v", err)
	}
	return res, current(t, st), src
}

func damagedConfig() Config {
	return testConfig(synthPeers, 28, time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC))
}

func damagedSource(t *testing.T, big, dump [][]byte) *bzSource {
	t.Helper()
	mem := &memSource{}
	rapid.Check(t, func(rt *rapid.T) { // only to use the synthetic encoders
		*mem = memSource{}
		ann := make([][]uint32, len(allPeers()))
		for slot := range ann {
			ann[slot] = make([]uint32, len(synthPrefixes))
			ann[slot][slot] = synthOrigins[0]
		}
		mem.add(FileRef{Name: "2026.11/RIBS/rib.20261107.0000.bz2", Start: synthDay0, Kind: KindRIB},
			ribBytes(rt, uint32(synthDay0.Unix()), ann)) //nolint:gosec // 2026
		for i := range 4 {
			at := synthDay0.Add(time.Duration(i) * updEvery)
			// Not at.Format of the whole name: the "2" of ".bz2" is a day to it.
			name := "2026.11/UPDATES/updates." + at.Format("20060102.1504") + ".bz2"
			mem.add(FileRef{Name: name, Start: at, Kind: KindUpdates},
				updateBytes(rt, uint32(at.Unix())+10, synthPeers[0], synthPrefixes[i], synthOrigins[1])) //nolint:gosec // 2026
		}
	})
	src := &bzSource{memSource: mem, versions: map[string][][]byte{bigUpdates: big}, opens: map[string]int{}}
	if dump != nil {
		mem.add(FileRef{Name: noonDump, Start: synthDay0.Add(12 * time.Hour), Kind: KindRIB}, nil)
		src.versions[noonDump] = dump
	}
	return src
}

func sameObjects(t *testing.T, got, want published) {
	t.Helper()
	if !bytes.Equal(got.seg, want.seg) {
		t.Errorf("segments differ: %d and %d bytes", len(got.seg), len(want.seg))
	}
	if !bytes.Equal(got.state, want.state) {
		t.Errorf("states differ: %d and %d bytes", len(got.state), len(want.state))
	}
}

func gapAt(t *testing.T, p published, at time.Time) bool {
	t.Helper()
	r, err := p.ix.Lookup(synthPrefixes[0].Addr(), at.Unix())
	if err != nil {
		t.Fatal(err)
	}
	return r.Gap
}

// flipBytes returns b with 64 bytes, chosen with a fixed seed, inverted.
func flipBytes(b []byte) []byte {
	out := slices.Clone(b)
	rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // reproducible test data
	for _, i := range rng.Perm(len(out))[:64] {
		out[i] ^= 0xff
	}
	return out
}

// failBlockCRC returns the bzip2 stream b with one bit of the stored checksum
// of its second block inverted: the block unpacks as before, and only the
// check after its last byte fails. Blocks start at any bit.
func failBlockCRC(t *testing.T, b []byte) []byte {
	t.Helper()
	const magic, mask = 0x314159265359, 1<<48 - 1
	var window uint64
	blocks := 0
	for bit := range len(b) * 8 {
		window = (window<<1 | uint64(b[bit/8]>>(7-bit%8)&1)) & mask
		if window != magic {
			continue
		}
		if blocks++; blocks == 2 {
			out := slices.Clone(b)
			at := bit + 1 // the checksum's first bit
			out[at/8] ^= 0x80 >> (at % 8)
			return out
		}
	}
	t.Fatalf("%d bzip2 blocks, want at least 2", blocks)
	return nil
}

// TestDamagedFile: an update file that is damaged however often it is read
// does not fail the run. It is read twice, its span is a coverage gap and it
// counts as one decode error. A corrupt one contributes no record: the
// published objects are byte for byte those of a run in which the file is
// missing. A cut-off one keeps the blocks that were verified.
func TestDamagedFile(t *testing.T) {
	testutil.NoLeaks(t)
	good := readTestdata(t, "updates.mrt.bz2")
	missingRes, missing, _ := damagedRun(t, [][]byte{nil}, nil)
	intactRes, _, _ := damagedRun(t, [][]byte{good}, nil)
	for _, tc := range []struct {
		name    string
		bad     []byte
		keepsIt bool // some of its records are applied
	}{
		{"flipped bytes", flipBytes(good), false},
		{"truncated", good[:len(good)*6/10], true},
		{"corrupt block in the middle", failBlockCRC(t, good), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, got, src := damagedRun(t, [][]byte{tc.bad}, nil)
			if n := src.opens[bigUpdates]; n != 2 {
				t.Errorf("the file was read %d times, want 2", n)
			}
			for _, at := range []time.Duration{6 * time.Hour, 9 * time.Hour, 12*time.Hour - time.Second} {
				if !gapAt(t, got, synthDay0.Add(at)) {
					t.Errorf("no gap at %s", synthDay0.Add(at))
				}
			}
			if gapAt(t, got, synthDay0.Add(3*time.Hour)) {
				t.Error("a gap in an intact file's span")
			}
			if j, err := json.Marshal(res); err != nil || !strings.Contains(string(j), `"decode_errors":1,`) {
				t.Errorf("result %s, %v: want decode_errors 1", j, err)
			}
			if !tc.keepsIt {
				sameObjects(t, got, missing)
				return
			}
			if res.UpdatesProcessed <= missingRes.UpdatesProcessed || res.UpdatesProcessed >= intactRes.UpdatesProcessed {
				t.Errorf("applied %d updates, want between %d and %d",
					res.UpdatesProcessed, missingRes.UpdatesProcessed, intactRes.UpdatesProcessed)
			}
		})
	}
}

// TestFailedBlockHandsOutRecords is why a corrupt file's records are all
// dropped: the decoder has already returned the damaged block's records when
// bzip2 notices.
func TestFailedBlockHandsOutRecords(t *testing.T) {
	good := readTestdata(t, "updates.mrt.bz2")
	slots, err := peerSlots(synthPeers)
	if err != nil {
		t.Fatal(err)
	}
	decode := func(b []byte) (int, error) {
		recs, _, err := decodeFile(t.Context(), bzip2.NewReader(bytes.NewReader(b)), slots, nil)
		return len(recs), err
	}
	all, err := decode(good)
	if err != nil {
		t.Fatal(err)
	}
	n, err := decode(failBlockCRC(t, good))
	var bad bzip2.StructuralError
	if !errors.As(err, &bad) || errors.Is(err, mrt.ErrTruncated) || !strings.Contains(err.Error(), "block checksum mismatch") {
		t.Fatalf("decode: %v, want a block checksum mismatch", err)
	}
	// Two 100 kB blocks of records out of more: the second was handed out.
	if n <= all/4 || n >= all {
		t.Fatalf("%d of %d records decoded before the error", n, all)
	}
}

// TestDamagedDownloadRetried: a file that is damaged the first time and good
// the second is published as if it had never been damaged.
func TestDamagedDownloadRetried(t *testing.T) {
	testutil.NoLeaks(t)
	good := readTestdata(t, "updates.mrt.bz2")
	_, want, _ := damagedRun(t, [][]byte{good}, nil)
	for _, tc := range []struct {
		name string
		bad  []byte
	}{
		{"corrupt", failBlockCRC(t, good)},
		{"truncated", good[:len(good)*6/10]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, got, src := damagedRun(t, [][]byte{tc.bad, good}, nil)
			if n := src.opens[bigUpdates]; n != 2 {
				t.Errorf("the file was read %d times, want 2", n)
			}
			if gapAt(t, got, synthDay0.Add(9*time.Hour)) {
				t.Error("a gap although the second download was good")
			}
			if j, err := json.Marshal(res); err != nil || !strings.Contains(string(j), `"decode_errors":0,`) {
				t.Errorf("result %s, %v: want decode_errors 0", j, err)
			}
			sameObjects(t, got, want)
		})
	}
}

// TestDamagedRetryDownloadFails: when the second download itself fails, the
// file is not known to be damaged upstream. The run fails and publishes
// nothing, so that the next one reads it again, rather than record a gap.
func TestDamagedRetryDownloadFails(t *testing.T) {
	testutil.NoLeaks(t)
	bad := failBlockCRC(t, readTestdata(t, "updates.mrt.bz2"))
	src := damagedSource(t, [][]byte{bad, {}}, nil)
	st := newStore(t)
	_, err := Full(t.Context(), damagedConfig(), src, st, day(0), day(1))
	if !errors.Is(err, errDownload) {
		t.Fatalf("full: %v, want the download's error", err)
	}
	if names, err := st.List(t.Context(), ""); err != nil || len(names) != 0 {
		t.Errorf("store holds %v, %v after a failed run", names, err)
	}
}

// TestCorruptDumpKeepsRoutes: a corrupt or cut-off table dump is skipped as a
// whole. The run goes on and publishes exactly what it would without that
// dump, so no route is withdrawn or changed by it.
func TestCorruptDumpKeepsRoutes(t *testing.T) {
	testutil.NoLeaks(t)
	big := [][]byte{readTestdata(t, "updates.mrt.bz2")}
	dump := readTestdata(t, "rib.mrt.bz2")
	_, without, _ := damagedRun(t, big, nil)
	_, resynced, _ := damagedRun(t, big, [][]byte{dump})
	if bytes.Equal(resynced.state, without.state) {
		t.Fatal("the intact dump changes nothing, so this test shows nothing")
	}
	for _, tc := range []struct {
		name string
		bad  []byte
	}{
		{"flipped bytes", flipBytes(dump)},
		{"truncated", dump[:len(dump)*6/10]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, got, _ := damagedRun(t, big, [][]byte{tc.bad})
			sameObjects(t, got, without)
		})
	}
}
