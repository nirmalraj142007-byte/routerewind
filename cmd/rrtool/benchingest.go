package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/bench"
	"github.com/nirmalraj142007-byte/routerewind/internal/ingest"
)

// runBenchIngest measures the decode pipeline's speed-up (V25, R18, R53): it
// decodes the same day of update files with each decoder count, reps times,
// and writes wall time, records/s, MB/s, speed-up against 1 decoder, the
// reorder buffer's peak, peak RSS and peak live heap, and a SHA-256 of the
// consumed record stream (it must not depend on the decoder count).
//
//	rrtool bench-ingest -day 2026-11-07 -workers 1,2,4,8 -reps 3 -out results/raw/concurrency/<date>-speedup-local.txt
func runBenchIngest(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	fs := flag.NewFlagSet("bench-ingest", flag.ContinueOnError)
	root := fs.String("root", "data/raw", "raw data root")
	collector := fs.String("collector", "route-views2", "RouteViews collector")
	peersPath := fs.String("peers", "data/peers.json", "peers JSON file")
	dayStr := fs.String("day", "2026-11-07", "UTC day whose update files are decoded (the pinned window's first day)")
	workersStr := fs.String("workers", "1,2,4,8", "decoder counts")
	reps := fs.Int("reps", 3, "runs per decoder count")
	downloaders := fs.Int("downloaders", ingest.DefaultDownloaders, "files opened at once")
	out := fs.String("out", "", "results file (default: stdout only)")
	cpuProfile := fs.String("cpuprofile", "", "write a CPU profile of the decode runs here")
	memProfile := fs.String("memprofile", "", "write an allocation profile of the decode runs here")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("bench-ingest: unexpected arguments: %v", fs.Args())
	}
	day, err := time.Parse(time.DateOnly, *dayStr)
	if err != nil {
		return fmt.Errorf("bench-ingest: -day: %w", err)
	}
	var workers []int
	for w := range strings.SplitSeq(*workersStr, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(w))
		if err != nil || n <= 0 {
			return fmt.Errorf("bench-ingest: -workers %q", *workersStr)
		}
		workers = append(workers, n)
	}
	if *reps <= 0 {
		return fmt.Errorf("bench-ingest: -reps %d", *reps)
	}
	peers, err := loadPeers(*peersPath)
	if err != nil {
		return err
	}
	src := ingest.DirSource{Root: *root, Collector: *collector}
	all, err := src.Files(ctx, day.Add(-time.Nanosecond), day.Add(24*time.Hour))
	if err != nil {
		return err
	}
	var files []ingest.FileRef
	var compressed int64
	for _, f := range all {
		if f.Kind != ingest.KindUpdates {
			continue
		}
		files = append(files, f)
		if fi, err := os.Stat(filepath.Join(*root, *collector, filepath.FromSlash(f.Name))); err == nil {
			compressed += fi.Size()
		}
	}
	if len(files) != 96 {
		return fmt.Errorf("bench-ingest: %d update files for %s under %s, want 96 (make fetch-pinned)", len(files), *dayStr, *root)
	}

	type row struct {
		workers, rep int
		st           ingest.Stats
		rssMiB       float64
		heapMiB      float64
		sum          string
	}
	if *cpuProfile != "" {
		f, err := createFile(*cpuProfile)
		if err != nil {
			return fmt.Errorf("bench-ingest: %w", err)
		}
		defer func() { _ = f.Close() }() // closed below; this is for the error paths
		if err := pprof.StartCPUProfile(f); err != nil {
			return fmt.Errorf("bench-ingest: %w", err)
		}
		defer pprof.StopCPUProfile() // a second stop does nothing
	}
	var rows []row
	biggest, biggestName := 0, ""
	for _, w := range workers {
		for rep := 1; rep <= *reps; rep++ {
			runtime.GC()
			debug.FreeOSMemory()
			resetPeakRSS()
			h := sha256.New()
			buf := make([]byte, 0, 1024*recordBytes)
			stop := sampleHeap()
			st, err := ingest.Run(ctx, src, files, ingest.PipelineConfig{Downloaders: *downloaders, Decoders: w, Peers: peers},
				func(b *ingest.Batch) error {
					if b.Err != nil {
						return fmt.Errorf("%s: %w", b.File.Name, b.Err)
					}
					if len(b.Records) > biggest {
						biggest, biggestName = len(b.Records), b.File.Name
					}
					for i := range b.Records {
						buf = appendRecord(buf, &b.Records[i])
						if len(buf) == cap(buf) {
							_, _ = h.Write(buf)
							buf = buf[:0]
						}
					}
					_, _ = h.Write(buf)
					buf = buf[:0]
					return nil
				})
			heap := stop()
			if err != nil {
				return fmt.Errorf("bench-ingest: %d decoders: %w", w, err)
			}
			r := row{workers: w, rep: rep, st: st, rssMiB: float64(peakRSS()) / (1 << 20), heapMiB: float64(heap) / (1 << 20),
				sum: hex.EncodeToString(h.Sum(nil))}
			rows = append(rows, r)
			log.Info("bench-ingest", "decoders", w, "rep", rep, "wall", st.Wall, "records", st.Records, "max_reorder", st.MaxReorder,
				"peak_rss_mib", int(r.rssMiB), "sha256", r.sum[:16])
		}
	}

	pprof.StopCPUProfile()
	if *memProfile != "" {
		if err := writeAllocProfile(*memProfile); err != nil {
			return fmt.Errorf("bench-ingest: %w", err)
		}
	}

	var b strings.Builder
	fmt.Fprintln(&b, bench.Header())
	fmt.Fprintf(&b, "# bench-ingest: decode %d update files of %s %s (%.1f MB bz2), %d listed peers, %d downloaders, %d reps per setting\n",
		len(files), *collector, *dayStr, float64(compressed)/1e6, len(peers), *downloaders, *reps)
	total := rows[0].st.Records
	fmt.Fprintf(&b, "# largest file: %s, %d records of listed peers (%.0f MB as Records), %.0f%% of the day's %d\n",
		biggestName, biggest, float64(biggest*recordBytes)/1e6, 100*float64(biggest)/float64(total), total)
	fmt.Fprintf(&b, "# one file is decoded by one decoder, so the wall time is at least that file's decode time:\n")
	fmt.Fprintf(&b, "# with decode time proportional to records, speed-up <= %d / %d = %.1fx however many decoders\n",
		total, biggest, float64(total)/float64(biggest))
	fmt.Fprintf(&b, "# consume hashes the record stream on the caller's goroutine (the reducer's place); decode = bzip2 + MRT + BGP parse\n")
	fmt.Fprintf(&b, "# speed-up = median wall at 1 decoder / median wall; MB/s = MRT bytes decoded per second; rss = VmHWM after clear_refs 5\n")
	for l := range strings.SplitSeq(strings.TrimSpace(bench.MachineReport()), "\n") {
		fmt.Fprintf(&b, "# machine %s\n", l)
	}
	fmt.Fprintln(&b)
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', tabwriter.AlignRight)
	_, _ = fmt.Fprintln(tw, "decoders\trep\twall_s\trecords\trecords/s\tMB/s\tdecode_busy_s\tconsume_busy_s\tadmit_wait_s\tmax_reorder\tpeak_rss_MiB\tpeak_heap_MiB\tstream_sha256\t")
	for _, r := range rows {
		s := r.st.Wall.Seconds()
		_, _ = fmt.Fprintf(tw, "%d\t%d\t%.2f\t%d\t%.0f\t%.1f\t%.1f\t%.2f\t%.1f\t%d\t%.0f\t%.0f\t%s\t\n", r.workers, r.rep, s, r.st.Records,
			float64(r.st.Records)/s, float64(r.st.DecodedBytes)/1e6/s, r.st.DecodeBusy.Seconds(), r.st.ConsumeBusy.Seconds(),
			r.st.AdmitWait.Seconds(), r.st.MaxReorder, r.rssMiB, r.heapMiB, r.sum)
	}
	_ = tw.Flush()
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "# summary: median of the reps")
	tw = tabwriter.NewWriter(&b, 0, 0, 2, ' ', tabwriter.AlignRight)
	_, _ = fmt.Fprintln(tw, "decoders\twall_s\tspeed-up\tefficiency\trecords/s\tMB/s\tmax_reorder\tbound\tpeak_rss_MiB\tsame_stream\t")
	var base float64
	firstSum := rows[0].sum
	for _, w := range workers {
		var walls []float64
		var r0 row
		maxReorder, rss, same := 0, 0.0, true
		for _, r := range rows {
			if r.workers != w {
				continue
			}
			walls = append(walls, r.st.Wall.Seconds())
			r0 = r
			maxReorder = max(maxReorder, r.st.MaxReorder)
			rss = max(rss, r.rssMiB)
			same = same && r.sum == firstSum
		}
		slices.Sort(walls)
		med := walls[len(walls)/2]
		if w == workers[0] {
			base = med * float64(workers[0])
		}
		sp := base / med
		_, _ = fmt.Fprintf(tw, "%d\t%.2f\t%.2f×\t%.0f%%\t%.0f\t%.1f\t%d\t%d\t%.0f\t%t\t\n", w, med, sp, 100*sp/float64(w),
			float64(r0.st.Records)/med, float64(r0.st.DecodedBytes)/1e6/med, maxReorder, 2*w, rss, same)
	}
	_ = tw.Flush()

	if _, err := io.WriteString(stdout, b.String()); err != nil {
		return fmt.Errorf("bench-ingest: %w", err)
	}
	if *out == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o750); err != nil {
		return fmt.Errorf("bench-ingest: %w", err)
	}
	if err := os.WriteFile(*out, []byte(b.String()), 0o644); err != nil { //nolint:gosec // committed evidence
		return fmt.Errorf("bench-ingest: %w", err)
	}
	return nil
}

func createFile(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, err
	}
	return os.Create(path) //nolint:gosec // operator-supplied output path
}

// writeAllocProfile writes every allocation since the start, as go test's
// -memprofile does.
func writeAllocProfile(path string) error {
	f, err := createFile(path)
	if err != nil {
		return err
	}
	runtime.GC() // brings the profile up to date
	return errors.Join(pprof.Lookup("allocs").WriteTo(f, 0), f.Close())
}

// recordBytes is the size of an ingest.Record.
const recordBytes = 28

// appendRecord appends r's fields, little-endian, to b.
func appendRecord(b []byte, r *ingest.Record) []byte {
	b = append(b, r.Addr[:]...)
	b = binary.LittleEndian.AppendUint32(b, r.T)
	b = binary.LittleEndian.AppendUint32(b, r.Origin)
	b = binary.LittleEndian.AppendUint16(b, r.Peer)
	return append(b, r.Bits, byte(r.Kind()))
}

// resetPeakRSS resets the kernel's peak-RSS mark (VmHWM) of this process.
func resetPeakRSS() {
	_ = os.WriteFile("/proc/self/clear_refs", []byte("5"), 0)
}

// peakRSS is VmHWM in bytes, or 0 when unknown.
func peakRSS() int64 {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for l := range strings.SplitSeq(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "VmHWM:"); ok {
			kb, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), "kB")), 10, 64)
			if err == nil {
				return kb << 10
			}
		}
	}
	return 0
}

// sampleHeap samples the live heap every 20 ms until the returned function
// is called, which returns the peak seen.
func sampleHeap() func() uint64 {
	const name = "/memory/classes/heap/objects:bytes"
	s := []metrics.Sample{{Name: name}}
	var peak uint64
	read := func() {
		metrics.Read(s)
		if s[0].Value.Kind() == metrics.KindUint64 {
			peak = max(peak, s[0].Value.Uint64())
		}
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		t := time.NewTicker(20 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				read()
			}
		}
	})
	return func() uint64 {
		close(done)
		wg.Wait()
		read()
		return peak
	}
}
