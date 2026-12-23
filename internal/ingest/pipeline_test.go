package ingest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

// slowSource is a memSource whose files open late, decode late (the first
// Read waits) or fail to open, by name. It records the order of Opens.
type slowSource struct {
	*memSource
	openDelay, readDelay map[string]time.Duration
	fail                 map[string]error
	onOpen               func(f FileRef) // called before an Open waits

	mu     sync.Mutex
	opened []string
}

func newSlowSource(m *memSource) *slowSource {
	return &slowSource{memSource: m, openDelay: map[string]time.Duration{}, readDelay: map[string]time.Duration{}, fail: map[string]error{}}
}

func (s *slowSource) Open(ctx context.Context, f FileRef) (io.ReadCloser, error) {
	s.mu.Lock()
	s.opened = append(s.opened, f.Name)
	s.mu.Unlock()
	if s.onOpen != nil {
		s.onOpen(f)
	}
	if err := sleepCtx(ctx, s.openDelay[f.Name]); err != nil {
		return nil, err
	}
	if err := s.fail[f.Name]; err != nil {
		return nil, err
	}
	rc, err := s.memSource.Open(ctx, f)
	if err != nil {
		return nil, err
	}
	return &slowReader{ReadCloser: rc, ctx: ctx, delay: s.readDelay[f.Name]}, nil
}

type slowReader struct {
	io.ReadCloser
	ctx   context.Context //nolint:containedctx // test reader
	delay time.Duration
}

func (r *slowReader) Read(p []byte) (int, error) {
	if d := r.delay; d > 0 {
		r.delay = 0
		if err := sleepCtx(r.ctx, d); err != nil {
			return 0, err
		}
	}
	return r.ReadCloser.Read(p)
}

// pipeFiles generates n files 15 minutes apart: table dumps and update files
// of the synthetic peers, some cut short (truncated) or with a damaged record.
func pipeFiles(rt *rapid.T, n int) *memSource {
	src := &memSource{}
	peers := allPeers()
	for i := range n {
		t := synthDay0.Add(time.Duration(i) * 15 * time.Minute)
		ts := uint32(t.Unix()) //nolint:gosec // 2026
		var b []byte
		var f FileRef
		if rapid.IntRange(0, 4).Draw(rt, "rib?") == 0 {
			ann := make([][]uint32, len(peers))
			for slot := range ann {
				ann[slot] = make([]uint32, len(synthPrefixes))
				for pi := range ann[slot] {
					if rapid.Bool().Draw(rt, "announced") {
						ann[slot][pi] = rapid.SampledFrom(synthOrigins).Draw(rt, "origin")
					}
				}
			}
			b = ribBytes(rt, ts, ann)
			f = FileRef{Name: t.Format("2006.01/RIBS/rib.20060102.1504.bz2"), Start: t, Kind: KindRIB}
		} else {
			for range rapid.IntRange(0, 40).Draw(rt, "records") {
				ts += rapid.Uint32Range(0, 30).Draw(rt, "dt")
				p := rapid.SampledFrom(peers).Draw(rt, "peer")
				pfx := rapid.SampledFrom(synthPrefixes).Draw(rt, "prefix")
				switch rapid.IntRange(0, 6).Draw(rt, "kind") {
				case 0:
					b = append(b, stateBytes(rt, ts, p, 6, 1)...)
				case 1:
					b = append(b, updateBytes(rt, ts, p, pfx, 0)...)
				default:
					b = append(b, updateBytes(rt, ts, p, pfx, rapid.SampledFrom(synthOrigins).Draw(rt, "origin"))...)
				}
			}
			f = FileRef{Name: t.Format("2006.01/UPDATES/updates.20060102.1504.bz2"), Start: t, Kind: KindUpdates}
		}
		if len(b) > 0 && rapid.IntRange(0, 9).Draw(rt, "cut?") == 0 {
			b = b[:rapid.IntRange(0, len(b)-1).Draw(rt, "cut at")]
		}
		src.add(f, b)
	}
	return src
}

// consumed is what consume saw of one batch.
type consumed struct {
	Index   int
	Name    string
	Records []Record
	Stats   mrt.Stats
	Opened  bool
	Err     string
}

func recorder(out *[]consumed) func(*Batch) error {
	return func(b *Batch) error {
		c := consumed{Index: b.Index, Name: b.File.Name, Stats: b.Stats, Opened: b.Opened}
		if len(b.Records) > 0 { // nil and empty (a recycled slice) are the same stream
			c.Records = slices.Clone(b.Records)
		}
		if b.Err != nil {
			c.Err = b.Err.Error()
		}
		*out = append(*out, c)
		return nil
	}
}

// pipelineGoroutines counts goroutines running pipeline code.
func pipelineGoroutines() int {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	n := 0
	for g := range strings.SplitSeq(string(buf), "\n\n") {
		if strings.Contains(g, "internal/ingest.Run.func") || strings.Contains(g, "internal/ingest.(*reorder)") {
			n++
		}
	}
	return n
}

// TestPipelineMatchesSequential: for any files, delays and pool sizes, the
// pipeline hands consume exactly the batches RunSequential does, in the same
// order: records, decode stats and errors included.
func TestPipelineMatchesSequential(t *testing.T) {
	testutil.NoLeaks(t)
	ctx := t.Context()
	rapid.Check(t, func(rt *rapid.T) {
		mem := pipeFiles(rt, rapid.IntRange(1, 60).Draw(rt, "files"))
		src := newSlowSource(mem)
		for _, f := range mem.files {
			if rapid.IntRange(0, 3).Draw(rt, "slow open?") == 0 {
				src.openDelay[f.Name] = time.Duration(rapid.IntRange(0, 1500).Draw(rt, "open µs")) * time.Microsecond
			}
			if rapid.IntRange(0, 3).Draw(rt, "slow decode?") == 0 {
				src.readDelay[f.Name] = time.Duration(rapid.IntRange(0, 1500).Draw(rt, "decode µs")) * time.Microsecond
			}
		}
		pc := PipelineConfig{
			Downloaders: rapid.IntRange(1, 4).Draw(rt, "downloaders"),
			Decoders:    rapid.IntRange(1, 8).Draw(rt, "decoders"),
			Peers:       synthPeers,
		}
		var seq, par []consumed
		if _, err := RunSequential(ctx, src, mem.files, pc, recorder(&seq)); err != nil {
			rt.Fatal(err)
		}
		st, err := Run(ctx, src, mem.files, pc, recorder(&par))
		if err != nil {
			rt.Fatal(err)
		}
		if !reflect.DeepEqual(seq, par) {
			rt.Fatalf("pipeline (%d decoders) differs from sequential:\nseq %+v\npar %+v", pc.Decoders, seq, par)
		}
		if st.Files != len(mem.files) || st.MaxReorder > 2*pc.Decoders {
			rt.Fatalf("stats %+v for %d files", st, len(mem.files))
		}
	})
	if n := pipelineGoroutines(); n != 0 {
		t.Fatalf("%d pipeline goroutines left", n)
	}
}

// synthFiles is a deterministic set of n update files for the synctest tests.
func synthFiles(t *testing.T, n int) *memSource {
	var mem *memSource
	rapid.Check(t, func(rt *rapid.T) { // only for the encoders' *rapid.T
		if mem != nil {
			return
		}
		mem = &memSource{}
		for i := range n {
			start := synthDay0.Add(time.Duration(i) * 15 * time.Minute)
			ts := uint32(start.Unix()) //nolint:gosec // 2026
			var b []byte
			for j := range 5 {
				p := synthPeers[(i+j)%len(synthPeers)]
				b = append(b, updateBytes(rt, ts+uint32(j), p, synthPrefixes[(i+j)%len(synthPrefixes)], synthOrigins[j%len(synthOrigins)])...) //nolint:gosec // small
			}
			mem.add(FileRef{Name: start.Format("2006.01/UPDATES/updates.20060102.1504.bz2"), Start: start, Kind: KindUpdates}, b)
		}
	})
	return mem
}

// TestSlowFileBound: with 4 decoders and file 3 taking 200 ms to arrive, the
// reorder buffer never holds more than 2 × 4 decoded files, nothing past the
// window [3, 11) is even opened while file 3 is late, and order holds.
func TestSlowFileBound(t *testing.T) {
	testutil.NoLeaks(t)
	mem := synthFiles(t, 40)
	synctest.Test(t, func(t *testing.T) {
		const decoders = 4
		src := newSlowSource(mem)
		slow := mem.files[3]
		src.openDelay[slow.Name] = 200 * time.Millisecond
		for _, f := range mem.files {
			if f != slow {
				src.readDelay[f.Name] = time.Millisecond
			}
		}
		var mu sync.Mutex
		maxOpened, slowDone := 0, false
		src.onOpen = func(f FileRef) {
			mu.Lock()
			defer mu.Unlock()
			if i := slices.Index(mem.files, f); !slowDone && i > maxOpened {
				maxOpened = i
			}
		}
		var got []int
		began := time.Now()
		st, err := Run(t.Context(), src, mem.files, PipelineConfig{Downloaders: 4, Decoders: decoders, Peers: synthPeers},
			func(b *Batch) error {
				if b.Index == 3 {
					mu.Lock()
					slowDone = true
					mu.Unlock()
				}
				got = append(got, b.Index)
				return b.Err
			})
		if err != nil {
			t.Fatal(err)
		}
		if want := seq(len(mem.files)); !slices.Equal(got, want) {
			t.Fatalf("consumed %v, want %v", got, want)
		}
		if st.MaxReorder > 2*decoders {
			t.Fatalf("reorder buffer held %d files, bound %d", st.MaxReorder, 2*decoders)
		}
		if st.MaxReorder < 2*decoders-1 {
			t.Fatalf("reorder buffer held at most %d files: the slow file did not fill the window", st.MaxReorder)
		}
		if maxOpened > 3+2*decoders-1 {
			t.Fatalf("file %d opened while file 3 was late; window ends at %d", maxOpened, 3+2*decoders)
		}
		if el := time.Since(began); el < 200*time.Millisecond {
			t.Fatalf("finished in %v of fake time, before the slow file", el)
		}
		t.Logf("max reorder %d (bound %d), max index opened while file 3 was late %d, admit wait %v",
			st.MaxReorder, 2*decoders, maxOpened, st.AdmitWait)
	})
}

func seq(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// TestCancel: cancelling the caller's context after 5 files stops Run with
// context.Canceled; files were consumed in order; and no pipeline goroutine
// is left (synctest.Test also fails if any goroutine of the bubble remains).
func TestCancel(t *testing.T) {
	testutil.NoLeaks(t)
	mem := synthFiles(t, 40)
	synctest.Test(t, func(t *testing.T) {
		src := newSlowSource(mem)
		for _, f := range mem.files {
			src.openDelay[f.Name] = 10 * time.Millisecond
			src.readDelay[f.Name] = 5 * time.Millisecond
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var got []int
		_, err := Run(ctx, src, mem.files, PipelineConfig{Downloaders: 4, Decoders: 4, Peers: synthPeers},
			func(b *Batch) error {
				got = append(got, b.Index)
				if len(got) == 5 {
					cancel()
				}
				return nil
			})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run: %v, want context.Canceled", err)
		}
		if !slices.Equal(got, seq(5)) {
			t.Fatalf("consumed %v, want %v", got, seq(5))
		}
		synctest.Wait()
		if n := pipelineGoroutines(); n != 0 {
			t.Fatalf("%d pipeline goroutines left after cancel", n)
		}
	})
}

// TestErrorStops: file 7 fails to open; consume returns the error, Run
// returns it, no later file is consumed and no goroutine is left.
func TestErrorStops(t *testing.T) {
	testutil.NoLeaks(t)
	mem := synthFiles(t, 40)
	errBoom := errors.New("boom")
	src := newSlowSource(mem)
	src.fail[mem.files[7].Name] = errBoom
	for i, f := range mem.files {
		src.readDelay[f.Name] = time.Duration(i%3) * 100 * time.Microsecond
	}
	var got []int
	_, err := Run(t.Context(), src, mem.files, PipelineConfig{Downloaders: 4, Decoders: 4, Peers: synthPeers},
		func(b *Batch) error {
			got = append(got, b.Index)
			if b.Err != nil {
				return fmt.Errorf("file %d: %w", b.Index, b.Err)
			}
			return nil
		})
	if !errors.Is(err, errBoom) {
		t.Fatalf("Run: %v, want %v", err, errBoom)
	}
	if !slices.Equal(got, seq(8)) {
		t.Fatalf("consumed %v, want %v", got, seq(8))
	}
	if n := pipelineGoroutines(); n != 0 {
		t.Fatalf("%d pipeline goroutines left", n)
	}
}

// TestProp_WorkersSameSegment: Full publishes the same segment and state
// bytes decoding sequentially and with 1, 2, 4 and 8 decoders.
func TestProp_WorkersSameSegment(t *testing.T) {
	testutil.NoLeaks(t)
	ctx := t.Context()
	clock := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	rapid.Check(t, func(rt *rapid.T) {
		src := synthSource(rt, 3)
		damageUpdates(rt, src)
		var want published
		for i, d := range []int{0, 1, 2, 4, 8} {
			cfg := testConfig(synthPeers, 2, clock)
			cfg.Sequential = d == 0
			cfg.Pipeline = PipelineConfig{Decoders: d, Downloaders: 2}
			st := newStore(t)
			if _, err := Full(ctx, cfg, src, st, day(0), day(3)); err != nil {
				rt.Fatal(err)
			}
			p := current(rt, st)
			if i == 0 {
				want = p
				continue
			}
			if p.m.Current.SHA256 != want.m.Current.SHA256 || !slices.Equal(p.seg, want.seg) || !slices.Equal(p.state, want.state) {
				rt.Fatalf("%d decoders: segment %s, sequential %s", d, p.m.Current.SHA256, want.m.Current.SHA256)
			}
		}
	})
}

// TestDumpsPassThrough: the pipeline never opens a table dump; each comes to
// consume unopened (Deferred), in its place in file order, with the update
// files around it decoded.
func TestDumpsPassThrough(t *testing.T) {
	testutil.NoLeaks(t)
	var mem *memSource
	rapid.Check(t, func(rt *rapid.T) {
		if mem == nil {
			mem = pipeFiles(rt, 60)
		}
	})
	src := newSlowSource(mem)
	var mu sync.Mutex
	dumpOpens := 0
	src.onOpen = func(f FileRef) {
		if f.Kind == KindRIB {
			mu.Lock()
			dumpOpens++
			mu.Unlock()
		}
	}
	var got []int
	dumps := 0
	st, err := Run(t.Context(), src, mem.files, PipelineConfig{Decoders: 8, Peers: synthPeers}, func(b *Batch) error {
		got = append(got, b.Index)
		isDump := b.File.Kind == KindRIB
		if b.Deferred != isDump || (isDump && (b.Opened || len(b.Records) > 0 || b.Err != nil)) || (!isDump && !b.Opened) {
			return fmt.Errorf("file %d (%s): deferred %t opened %t, %d records, err %w", b.Index, b.File.Kind, b.Deferred, b.Opened, len(b.Records), b.Err)
		}
		if isDump {
			dumps++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, seq(len(mem.files))) {
		t.Fatalf("consumed %v", got)
	}
	if dumpOpens != 0 || dumps == 0 || st.Dumps != dumps {
		t.Fatalf("pipeline opened %d dumps; %d dumps consumed, stats say %d", dumpOpens, dumps, st.Dumps)
	}
}
