package ingest

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"
)

// mrtSource serves decompressed files from memory.
type mrtSource map[string][]byte

func (mrtSource) Files(context.Context, time.Time, time.Time) ([]FileRef, error) { return nil, nil }

func (s mrtSource) Open(_ context.Context, f FileRef) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(s[f.Name])), nil
}

// BenchmarkDecode decodes the 96 update files of the pinned window's first day
// on one goroutine. They are decompressed first (1.3 GB in memory):
// compress/bzip2 is two thirds of the ingest job's CPU and is not ours to
// change. Skipped without data/raw.
func BenchmarkDecode(b *testing.B) {
	dir := DirSource{Root: realRoot, Collector: "route-views2"}
	all, err := dir.Files(b.Context(), realDay1.Add(-time.Nanosecond), realDay1.Add(24*time.Hour))
	if err != nil {
		b.Fatal(err)
	}
	src := mrtSource{}
	var files []FileRef
	var size int64
	for _, f := range all {
		if f.Kind != KindUpdates {
			continue
		}
		rc, err := dir.Open(b.Context(), f)
		if err != nil {
			b.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close() // read-only
		if err != nil {
			b.Fatal(err)
		}
		src[f.Name] = data
		files = append(files, f)
		size += int64(len(data))
	}
	if len(files) != 96 {
		b.Skipf("%d of 96 update files of %s under %s (make fetch-pinned)", len(files), realDay1.Format(time.DateOnly), realRoot)
	}
	pc := PipelineConfig{Peers: realPeers(b)}
	b.Run("size=1d", func(b *testing.B) {
		b.SetBytes(size)
		b.ReportAllocs()
		var records int64
		for b.Loop() {
			st, err := RunSequential(b.Context(), src, files, pc, func(b *Batch) error { return b.Err })
			if err != nil {
				b.Fatal(err)
			}
			records = st.Records
		}
		b.ReportMetric(float64(records), "records/op")
	})
}
