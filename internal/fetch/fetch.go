package fetch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"
)

const (
	// DefaultParallel is the number of concurrent downloads: polite to
	// RouteViews, which publishes no rate limit.
	DefaultParallel = 4
	// UserAgent identifies the downloader to archive operators.
	UserAgent = "RouteRewind/0.1 (+https://github.com/nirmalraj142007-byte/routerewind)"

	perFileTimeout = 10 * time.Minute
	maxAttempts    = 3
	backoffBase    = 500 * time.Millisecond
	backoffCap     = 8 * time.Second
	errBodyLimit   = 64 << 10
)

// Mode selects how existing files and recorded checksums are treated.
type Mode int

const (
	// Record downloads what is missing and records SHA-256 and size of
	// every file. A file already on disk without a recorded SHA is hashed
	// and recorded, not downloaded again.
	Record Mode = iota
	// Verify checks every file against its recorded SHA-256, downloading
	// files that are not on disk and checking them too.
	Verify
)

func (m Mode) String() string {
	switch m {
	case Record:
		return "record"
	case Verify:
		return "verify"
	default:
		return fmt.Sprintf("Mode(%d)", int(m))
	}
}

// ParseMode parses "record" or "verify".
func ParseMode(s string) (Mode, error) {
	switch s {
	case "record":
		return Record, nil
	case "verify":
		return Verify, nil
	default:
		return 0, fmt.Errorf("fetch: unknown mode %q (want record or verify)", s)
	}
}

var (
	// ErrMissing means the upstream server answered 404 for a file.
	ErrMissing = errors.New("fetch: file missing upstream")
	// ErrChecksum means a file's SHA-256 differs from the recorded one.
	ErrChecksum = errors.New("fetch: checksum mismatch")
	// ErrNoChecksum means Verify mode met an entry with no recorded SHA-256.
	ErrNoChecksum = errors.New("fetch: no recorded checksum")
	// ErrStatus is an HTTP status other than 200, 404, 429 or 5xx, or a
	// retryable status that persisted through every attempt.
	ErrStatus = errors.New("fetch: unexpected HTTP status")
	// ErrBadEntry is an entry with an empty URL, an unsafe path or a
	// duplicate path.
	ErrBadEntry = errors.New("fetch: invalid entry")
)

// Stats summarises one Fetch run.
type Stats struct {
	Planned         int
	Downloaded      int
	Skipped         int // already on disk and matching (or newly recorded)
	Missing         int // 404 upstream
	Failed          int // any other error
	BytesDownloaded int64
	BytesTotal      int64 // size of every file that ended up present and checked
}

// Fetch downloads entries into root with at most parallel concurrent
// requests (DefaultParallel when parallel <= 0) and returns the entries with
// SHA256 and Bytes filled where the file is present.
//
// A 404 marks that entry as ErrMissing and the run continues; at the end the
// returned error joins every per-file error (test with errors.Is). On a
// cancelled ctx Fetch stops promptly; partly written files are removed and
// never renamed into place.
func Fetch(ctx context.Context, c *http.Client, entries []Entry, root string, parallel int, mode Mode, log *slog.Logger) ([]Entry, error) {
	out, _, err := FetchWithStats(ctx, c, entries, root, parallel, mode, log)
	return out, err
}

type outcome int

const (
	outFailed outcome = iota
	outSkipped
	outDownloaded
	outMissing
)

// FetchWithStats is Fetch that also reports counts for a run summary.
func FetchWithStats(ctx context.Context, c *http.Client, entries []Entry, root string, parallel int, mode Mode, log *slog.Logger) ([]Entry, Stats, error) {
	return FetchWithTimeout(ctx, c, entries, root, parallel, mode, 0, log)
}

// FetchWithTimeout is FetchWithStats with the time limit for one file
// (every attempt included); perFile <= 0 means the default, 10 minutes. A
// slow archive can need longer for a large RIB.
func FetchWithTimeout(ctx context.Context, c *http.Client, entries []Entry, root string, parallel int, mode Mode, perFile time.Duration, log *slog.Logger) ([]Entry, Stats, error) {
	if perFile <= 0 {
		perFile = perFileTimeout
	}
	stats := Stats{Planned: len(entries)}
	if err := validateEntries(entries); err != nil {
		return nil, stats, err
	}
	if c == nil {
		c = http.DefaultClient
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if parallel <= 0 {
		parallel = DefaultParallel
	}
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, stats, fmt.Errorf("fetch: create root: %w", err)
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, stats, fmt.Errorf("fetch: open root: %w", err)
	}
	defer func() { _ = r.Close() }() // read-side handle; nothing to flush

	f := &fetcher{
		retrier: newRetrier(log),
		client:  c,
		root:    r,
		mode:    mode,
		perFile: perFile,
	}

	out := slices.Clone(entries)
	results := make([]outcome, len(entries))
	errs := make([]error, len(entries))
	downloaded := make([]int64, len(entries))

	var g errgroup.Group
	g.SetLimit(parallel)
	for i := range out {
		if ctx.Err() != nil {
			break
		}
		g.Go(func() error {
			out[i], results[i], downloaded[i], errs[i] = f.one(ctx, out[i])
			return nil // per-file errors are collected, not fatal to the run
		})
	}
	_ = g.Wait() // goroutines never return an error

	var joined []error
	cancelled := ctx.Err()
	for i, e := range out {
		if errs[i] != nil {
			if cancelled != nil && errors.Is(errs[i], cancelled) {
				continue // reported once below
			}
			joined = append(joined, errs[i])
		}
		switch results[i] {
		case outDownloaded:
			stats.Downloaded++
		case outSkipped:
			stats.Skipped++
		case outMissing:
			stats.Missing++
		default:
			stats.Failed++
		}
		stats.BytesDownloaded += downloaded[i]
		if errs[i] == nil {
			stats.BytesTotal += e.Bytes
		}
	}
	if cancelled != nil {
		joined = append(joined, fmt.Errorf("fetch: stopped: %w", cancelled))
	}
	return out, stats, errors.Join(joined...)
}

func validateEntries(entries []Entry) error {
	seen := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if e.URL == "" {
			return fmt.Errorf("%w: %q has no URL", ErrBadEntry, e.Path)
		}
		if !filepath.IsLocal(filepath.FromSlash(e.Path)) {
			return fmt.Errorf("%w: path %q is not a local relative path", ErrBadEntry, e.Path)
		}
		if _, dup := seen[e.Path]; dup {
			return fmt.Errorf("%w: duplicate path %q", ErrBadEntry, e.Path)
		}
		seen[e.Path] = struct{}{}
	}
	return nil
}

type fetcher struct {
	retrier
	client  *http.Client
	root    *os.Root
	mode    Mode
	perFile time.Duration
}

// one brings a single entry to the wanted state. It returns the updated
// entry, what happened, the bytes downloaded and any error.
func (f *fetcher) one(ctx context.Context, e Entry) (Entry, outcome, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, f.perFile)
	defer cancel()
	p := filepath.FromSlash(e.Path)

	sum, n, err := hashFile(f.root, p)
	switch {
	case err == nil:
		switch {
		case e.SHA256 == "" && f.mode == Verify:
			return e, outFailed, 0, fmt.Errorf("%s: %w", e.Path, ErrNoChecksum)
		case e.SHA256 == "":
			e.SHA256, e.Bytes = sum, n
			f.log.Debug("recorded existing file", "path", e.Path, "bytes", n)
			return e, outSkipped, 0, nil
		case sum == e.SHA256:
			e.Bytes = n
			f.log.Debug("verified existing file", "path", e.Path, "bytes", n)
			return e, outSkipped, 0, nil
		case f.mode == Verify:
			return e, outFailed, 0, fmt.Errorf("%s: %w: have %s, want %s", e.Path, ErrChecksum, sum, e.SHA256)
		default:
			f.log.Warn("local file does not match lock; downloading again", "path", e.Path)
		}
	case errors.Is(err, fs.ErrNotExist):
		if f.mode == Verify && e.SHA256 == "" {
			return e, outFailed, 0, fmt.Errorf("%s: %w", e.Path, ErrNoChecksum)
		}
	default:
		return e, outFailed, 0, fmt.Errorf("%s: hash existing file: %w", e.Path, err)
	}

	var attempts int
	err = f.retry(ctx, e.URL, func(ctx context.Context) error {
		attempts++
		sum, n, err = f.download(ctx, e.URL, p, e.SHA256)
		return err
	})
	if err != nil {
		if errors.Is(err, ErrMissing) {
			f.log.Warn("missing upstream", "url", e.URL)
			return e, outMissing, 0, err
		}
		return e, outFailed, 0, fmt.Errorf("%s: %w", e.Path, err)
	}
	e.SHA256, e.Bytes = sum, n
	f.log.Info("downloaded", "path", e.Path, "bytes", n, "attempts", attempts)
	return e, outDownloaded, n, nil
}

// download performs one GET of url into p via p.part, hashing on the way.
// The file is renamed into place only after a complete body, a matching
// checksum (when want is set) and an fsync.
func (f *fetcher) download(ctx context.Context, url, p, want string) (sum string, n int64, err error) {
	resp, err := get(ctx, f.client, url)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = resp.Body.Close() }() // body fully read or abandoned; close cannot lose data

	if err := f.root.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return "", 0, fmt.Errorf("create directory: %w", err)
	}
	part := p + ".part"
	out, err := f.root.OpenFile(part, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644) //nolint:gosec // public data, readable by the ingest job
	if err != nil {
		return "", 0, fmt.Errorf("create %s: %w", part, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = out.Close()
			_ = f.root.Remove(part)
		}
	}()

	h := sha256.New()
	n, err = io.Copy(io.MultiWriter(out, h), retryableReader{resp.Body})
	if err != nil {
		if ctx.Err() != nil {
			return "", 0, fmt.Errorf("read body: %w", ctx.Err())
		}
		return "", 0, fmt.Errorf("read body: %w", err)
	}
	sum = hex.EncodeToString(h.Sum(nil))
	if want != "" && sum != want {
		return "", 0, fmt.Errorf("%w: upstream has %s, lock has %s", ErrChecksum, sum, want)
	}
	if err := out.Sync(); err != nil {
		return "", 0, fmt.Errorf("fsync %s: %w", part, err)
	}
	if err := out.Close(); err != nil {
		return "", 0, fmt.Errorf("close %s: %w", part, err)
	}
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if err := f.root.Rename(part, p); err != nil {
		return "", 0, fmt.Errorf("rename %s: %w", part, err)
	}
	committed = true
	syncDir(f.root, filepath.Dir(p))
	return sum, n, nil
}

// Get issues one GET with the downloader's User-Agent and classifies the
// response: on success the caller owns resp.Body; 404 is ErrMissing; 429,
// 5xx and network errors are retryable (IsRetryable); other statuses are
// permanent. It does not retry.
func Get(ctx context.Context, c *http.Client, url string) (*http.Response, error) {
	return get(ctx, c, url)
}

// IsRetryable reports whether err is transient: a network error, 429 or 5xx.
func IsRetryable(err error) bool { return isRetryable(err) }

// MarkRetryable marks err as transient for IsRetryable.
func MarkRetryable(err error) error { return retryable(err) }

// FullJitter returns the sleep before retry n (0-based): a uniform random
// duration in [0, min(maxSleep, base*2^n)).
func FullJitter(n int, base, maxSleep time.Duration) time.Duration {
	return retrier{base: base, cap: maxSleep}.backoff(n)
}

// Backoff policy of Fetch, also used by the streamed ingest source.
const (
	MaxAttempts = maxAttempts
	BackoffBase = backoffBase
	BackoffCap  = backoffCap
)

// get issues one GET and classifies the response. On success the caller
// owns resp.Body. 404 is ErrMissing; 429, 5xx and network errors are
// retryable; other statuses are permanent.
func get(ctx context.Context, c *http.Client, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", UserAgent)
	resp, err := c.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("GET %s: %w", url, ctx.Err())
		}
		return nil, retryable(fmt.Errorf("GET %s: %w", url, err))
	}
	switch {
	case resp.StatusCode == http.StatusOK:
		return resp, nil
	case resp.StatusCode == http.StatusNotFound:
		drain(resp)
		return nil, fmt.Errorf("%s: %w", url, ErrMissing)
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		drain(resp)
		return nil, retryable(fmt.Errorf("GET %s: %w: %s", url, ErrStatus, resp.Status))
	default:
		drain(resp)
		return nil, fmt.Errorf("GET %s: %w: %s", url, ErrStatus, resp.Status)
	}
}

// drain reads a little of an unwanted body so the connection can be reused.
func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, errBodyLimit))
	_ = resp.Body.Close()
}

func hashFile(root *os.Root, p string) (string, int64, error) {
	file, err := root.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = file.Close() }() // opened read-only
	h := sha256.New()
	n, err := io.Copy(h, file)
	if err != nil {
		return "", 0, fmt.Errorf("read %s: %w", p, err)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// syncDir makes a rename durable. Failure is not fatal: the file itself is
// already fsynced, and some filesystems do not support directory fsync.
func syncDir(root *os.Root, dir string) {
	d, err := root.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// retryableError marks an error as transient (network, 429, 5xx).
type retryableError struct{ err error }

func (e retryableError) Error() string { return e.err.Error() }
func (e retryableError) Unwrap() error { return e.err }

func retryable(err error) error { return retryableError{err} }

func isRetryable(err error) bool {
	var r retryableError
	return errors.As(err, &r)
}

// retryableReader marks body read errors (a connection dropped mid-file) as
// retryable, so they are distinguished from local write errors.
type retryableReader struct{ r io.Reader }

func (rr retryableReader) Read(p []byte) (int, error) {
	n, err := rr.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = retryable(err)
	}
	return n, err
}

// retrier runs an operation up to attempts times with exponential backoff
// and full jitter. Inputs are immutable archive files, so retrying is safe.
type retrier struct {
	log      *slog.Logger
	attempts int
	base     time.Duration
	cap      time.Duration
}

func newRetrier(log *slog.Logger) retrier {
	return retrier{log: log, attempts: maxAttempts, base: backoffBase, cap: backoffCap}
}

func (r retrier) retry(ctx context.Context, what string, op func(context.Context) error) error {
	var err error
	for attempt := range r.attempts {
		if attempt > 0 {
			d := r.backoff(attempt - 1)
			r.log.Warn("retrying", "url", what, "attempt", attempt+1, "of", r.attempts, "sleep", d, "err", err)
			if serr := sleep(ctx, d); serr != nil {
				return fmt.Errorf("%w (last error: %w)", serr, err)
			}
		}
		err = op(ctx)
		if err == nil || !isRetryable(err) || ctx.Err() != nil {
			return err
		}
	}
	return fmt.Errorf("gave up after %d attempts: %w", r.attempts, err)
}

// backoff returns the sleep before retry n (0-based): full jitter, a
// uniform random duration in [0, min(cap, base*2^n)).
func (r retrier) backoff(n int) time.Duration {
	ceil := r.cap
	if n < 32 {
		if b := r.base << n; b > 0 && b < ceil {
			ceil = b
		}
	}
	if ceil <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(ceil))) //nolint:gosec // jitter, not security
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
