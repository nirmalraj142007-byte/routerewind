package ingest

import (
	"compress/bzip2"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/fetch"
)

// HTTPSource reads the RouteViews archive over HTTP (blueprint §6, R60). It
// lists files with fetch.Plan and streams each body through bzip2 straight
// into the decoder: no temporary files, since a Cloud Run job's filesystem
// is held in memory.
//
// A file is retried whole, up to Attempts times in all, with exponential
// backoff and full jitter, on network errors, 429 and 5xx, whether the
// request fails or the body breaks off mid-stream (the new body's first bytes,
// already decoded, are skipped: archive files are immutable). A 404 is not
// retried: the file is recorded as a coverage gap and Open returns an error
// wrapping fetch.ErrMissing, which the ingest run treats as a gap.
//
// Use it by pointer; it is safe for concurrent use.
type HTTPSource struct {
	Collector string
	Base      string       // archive root; "" is fetch.ArchiveBase
	Client    *http.Client // nil: a client with a 30 s response-header timeout
	Log       *slog.Logger // nil: slog.Default()

	// Retry policy; zero values are fetch's (3 attempts, 500 ms, 8 s).
	Attempts                int
	BackoffBase, BackoffCap time.Duration

	initOnce sync.Once
	client   *http.Client
	requests atomic.Int64
	mu       sync.Mutex
	gaps     []FileRef
}

func (s *HTTPSource) init() {
	s.initOnce.Do(func() {
		s.client = s.Client
		if s.client == nil {
			tr, _ := http.DefaultTransport.(*http.Transport)
			tr = tr.Clone()
			tr.ResponseHeaderTimeout = 30 * time.Second
			s.client = &http.Client{Transport: tr}
		}
		if s.Base == "" {
			s.Base = fetch.ArchiveBase
		}
		if s.Attempts <= 0 {
			s.Attempts = fetch.MaxAttempts
		}
		if s.BackoffBase <= 0 {
			s.BackoffBase = fetch.BackoffBase
		}
		if s.BackoffCap <= 0 {
			s.BackoffCap = fetch.BackoffCap
		}
	})
}

func (s *HTTPSource) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// Gaps returns the files that were missing upstream (404), in the order met.
func (s *HTTPSource) Gaps() []FileRef {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]FileRef(nil), s.gaps...)
}

// Requests returns how many GET requests were sent.
func (s *HTTPSource) Requests() int64 { return s.requests.Load() }

// Files lists the planned files with after < Start < upTo, in input order.
// Whether each exists is found out when it is opened.
func (s *HTTPSource) Files(ctx context.Context, after, upTo time.Time) ([]FileRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("ingest: list: %w", err)
	}
	if !after.Before(upTo) {
		return nil, nil
	}
	entries, err := fetch.Plan(s.Collector, after, upTo, true, true)
	if err != nil {
		return nil, fmt.Errorf("ingest: list: %w", err)
	}
	var out []FileRef
	for _, e := range entries {
		name, ok := strings.CutPrefix(e.Path, s.Collector+"/")
		if !ok {
			return nil, fmt.Errorf("ingest: list: unexpected path %s", e.Path)
		}
		f, ok := parseName(name)
		if ok && f.Start.After(after) && f.Start.Before(upTo) {
			out = append(out, f)
		}
	}
	SortFiles(out)
	return out, nil
}

// parseName parses "2026.11/UPDATES/updates.20261107.0000.bz2".
func parseName(name string) (FileRef, bool) {
	base := name[strings.LastIndexByte(name, '/')+1:]
	kind, stem := KindUpdates, "updates."
	if strings.HasPrefix(base, "rib.") {
		kind, stem = KindRIB, "rib."
	}
	stamp, ok := strings.CutPrefix(base, stem)
	if !ok {
		return FileRef{}, false
	}
	t, err := time.Parse("20060102.1504", strings.TrimSuffix(stamp, ".bz2"))
	if err != nil {
		return FileRef{}, false
	}
	return FileRef{Name: name, Start: t, Kind: kind}, true
}

// Open starts streaming the file and returns its decompressed MRT bytes.
func (s *HTTPSource) Open(ctx context.Context, f FileRef) (io.ReadCloser, error) {
	s.init()
	b := &retryBody{s: s, ctx: ctx, f: f, url: fetch.ArchiveURL(s.Base, s.Collector, f.Name), size: -1}
	if err := b.get(); err != nil {
		return nil, fmt.Errorf("ingest: open %s: %w", f.Name, err)
	}
	rc := &httpFile{body: b}
	rc.r = b
	if strings.HasSuffix(f.Name, ".bz2") {
		rc.r = bzip2.NewReader(b)
	}
	return rc, nil
}

// httpFile is an opened file: the decompressor over the retrying body. Its
// CompressedBytes method lets mrt report bytes read.
type httpFile struct {
	r    io.Reader
	body *retryBody
}

func (h *httpFile) Read(p []byte) (int, error) { return h.r.Read(p) }
func (h *httpFile) Close() error               { return h.body.close() }

// DownloadErr reports whether the bytes received are all the server
// announced: it reads whatever the decompressor left of the body, and returns
// why the download was given up, or nil. The decompressor over a body that
// stopped short can report a truncated or damaged stream; this tells a broken
// download from a damaged file.
func (h *httpFile) DownloadErr() error {
	if h.body.failed == nil {
		// Its error is the one kept in failed; a cancelled ctx is the
		// caller's to check.
		_, _ = io.Copy(io.Discard, h.body)
	}
	return h.body.failed
}

// CompressedBytes is the number of body bytes delivered so far.
func (h *httpFile) CompressedBytes() int64 { return h.body.off }

// retryBody is one file's body. A read that fails mid-stream with a
// transient error re-requests the whole file, skips the bytes already
// delivered and goes on, within the file's attempt budget. A body that ends
// before the Content-Length announced has failed, however it ends. With none
// announced, only an error the transport reports (a chunked body without its
// last chunk, a reset) can tell: a body delimited by the connection's close
// that stops short looks whole.
type retryBody struct {
	s        *HTTPSource
	ctx      context.Context //nolint:containedctx // the stream's lifetime is the Open call's ctx
	f        FileRef
	url      string
	attempts int
	off      int64 // bytes delivered
	size     int64 // bytes announced; -1: none
	resp     *http.Response
	failed   error // a read gave up: the file is not whole
}

// get requests the file, retrying transient failures while attempts remain.
func (b *retryBody) get() error {
	s := b.s
	var err error
	for b.attempts < s.Attempts {
		if b.attempts > 0 {
			d := fetch.FullJitter(b.attempts-1, s.BackoffBase, s.BackoffCap)
			s.log().Warn("retrying", "file", b.f.Name, "attempt", b.attempts+1, "of", s.Attempts, "sleep", d, "err", err)
			if serr := sleepCtx(b.ctx, d); serr != nil {
				return fmt.Errorf("%w (last error: %w)", serr, err)
			}
		}
		b.attempts++
		s.requests.Add(1)
		var resp *http.Response
		resp, err = fetch.Get(b.ctx, s.client, b.url)
		switch {
		case err == nil:
			if b.off > 0 {
				if _, err = io.CopyN(io.Discard, resp.Body, b.off); err != nil {
					_ = resp.Body.Close()
					err = fetch.MarkRetryable(fmt.Errorf("skip %d bytes: %w", b.off, err))
					continue
				}
			}
			b.resp = resp
			if resp.ContentLength >= 0 {
				b.size = resp.ContentLength
			}
			return nil
		case errors.Is(err, fetch.ErrMissing):
			s.mu.Lock()
			s.gaps = append(s.gaps, b.f)
			s.mu.Unlock()
			s.log().Warn("file missing upstream: coverage gap", "file", b.f.Name)
			return err
		case !fetch.IsRetryable(err) || b.ctx.Err() != nil:
			return err
		}
	}
	if err == nil { // the attempts were used up before this call
		return fmt.Errorf("gave up after %d attempts", b.attempts)
	}
	return fmt.Errorf("gave up after %d attempts: %w", b.attempts, err)
}

func (b *retryBody) Read(p []byte) (int, error) {
	for {
		if b.resp == nil {
			return 0, errors.New("ingest: read after a failed retry")
		}
		n, err := b.resp.Body.Read(p)
		b.off += int64(n)
		if errors.Is(err, io.EOF) && b.off < b.size {
			err = io.ErrUnexpectedEOF
		}
		if err == nil || errors.Is(err, io.EOF) || n > 0 {
			if err != nil && !errors.Is(err, io.EOF) {
				err = nil // report the error on the next Read, with no bytes
			}
			return n, err
		}
		if b.ctx.Err() != nil {
			return 0, fmt.Errorf("ingest: read %s: %w", b.f.Name, b.ctx.Err())
		}
		_ = b.resp.Body.Close()
		b.resp = nil
		b.s.log().Warn("body broke off", "file", b.f.Name, "at", b.off, "err", err)
		last := fetch.MarkRetryable(err)
		if gerr := b.get(); gerr != nil {
			b.failed = fmt.Errorf("ingest: read %s: %w (after: %w)", b.f.Name, gerr, last)
			return 0, b.failed
		}
	}
}

func (b *retryBody) close() error {
	if b.resp == nil {
		return nil
	}
	err := b.resp.Body.Close()
	b.resp = nil
	return err
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Latest returns the end of the newest update file the archive lists that is
// complete by now: its start plus updateEvery, at or before now. It looks in
// now's month and, if that has none yet, the month before. A file is listed
// once it is fully written, so every file up to the returned time can be
// opened (one that is missing anyway is a gap, as ever).
func (s *HTTPSource) Latest(ctx context.Context, now time.Time, updateEvery time.Duration) (time.Time, error) {
	s.init()
	now = now.UTC()
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	for _, m := range []time.Time{month, month.AddDate(0, -1, 0)} {
		dir := m.Format("2006.01") + "/UPDATES/"
		s.requests.Add(1)
		hrefs, err := fetch.ListDir(ctx, s.client, fetch.ArchiveURL(s.Base, s.Collector, dir))
		if err != nil {
			return time.Time{}, fmt.Errorf("ingest: latest: %w", err)
		}
		var latest time.Time
		for _, h := range hrefs {
			f, ok := parseName(dir + path.Base(h))
			if !ok || f.Kind != KindUpdates {
				continue
			}
			if end := f.Start.Add(updateEvery); !end.After(now) && end.After(latest) {
				latest = end
			}
		}
		if !latest.IsZero() {
			return latest, nil
		}
	}
	return time.Time{}, fmt.Errorf("ingest: latest: no complete update file listed for %s or the month before", month.Format("2006.01"))
}
