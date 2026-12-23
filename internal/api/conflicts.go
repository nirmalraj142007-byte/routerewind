package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

// Limits of GET /v1/conflicts.
const (
	defaultConflictsLimit = 20
	maxConflictsLimit     = 100
	// defaultConflictsCap caps what is read and held per dataset.
	defaultConflictsCap = 32 << 20
	// conflictsMissTTL is how long "no file for this dataset" is remembered,
	// so a dataset without a file does not list the store on every request.
	conflictsMissTTL = 30 * time.Second
	// conflictsReadTimeout bounds one shared read of the store.
	conflictsReadTimeout = 10 * time.Second
)

// conflictsName matches conflicts/<dataset>/gen-<N>.json (revision 0) and
// gen-<N>.r<R>.json: revision R of the conflicts of index generation N. A
// revision is a new object, so no file is ever replaced.
var conflictsName = regexp.MustCompile(`^gen-(\d+)(?:\.r(\d+))?\.json$`)

// ConflictItem is one ranked conflict of a conflicts file. Fields a file does
// not have are left out of the answer.
type ConflictItem struct {
	Rank            int             `json:"rank"`
	Child           string          `json:"child"`
	ChildOrigins    []uint32        `json:"child_origins"`
	Ancestor        string          `json:"ancestor"`
	AncestorOrigins []uint32        `json:"ancestor_origins"`
	Start           string          `json:"start"`
	End             string          `json:"end"`
	PeersSeen       uint8           `json:"peers_seen"`
	Addresses       uint64          `json:"addresses"`
	Novel           *bool           `json:"novel,omitempty"`
	Spread60        *uint8          `json:"spread_60s,omitempty"`
	Unrelated       *bool           `json:"unrelated,omitempty"`
	Evidence        json.RawMessage `json:"evidence,omitempty"`
}

// conflictsFile is conflicts/<dataset>/gen-<N>[.r<R>].json, written by rrtool.
type conflictsFile struct {
	Generation    uint64         `json:"generation"`
	Ranking       string         `json:"ranking"`
	RankingCommit string         `json:"ranking_commit,omitempty"`
	From          string         `json:"from,omitempty"` // the window the conflicts were found in
	To            string         `json:"to,omitempty"`
	NRanked       int            `json:"n_ranked,omitempty"` // conflicts ranked; Items may be the top of them
	Total         int            `json:"total"`
	Items         []ConflictItem `json:"items"`

	revision uint64 // from the object name
	name     string
}

// conflictsEntry is what the cache holds for a dataset: the file chosen for
// key, or (file nil) that there was none until missUntil.
type conflictsEntry struct {
	key       uint64
	file      *conflictsFile
	missUntil time.Time
}

// conflictsKey names one read of the store.
type conflictsKey struct {
	dataset string
	gen     uint64
}

// conflictsRead is one read of the store, shared by the requests waiting for
// it. file and err are set before done is closed, and only read after.
type conflictsRead struct {
	done chan struct{}
	file *conflictsFile
	err  error
}

// Conflicts reads conflicts/<dataset>/ files from a store and keeps the
// parsed file chosen for the dataset's serving generation. A read of the
// store is shared by the requests that need it, runs on a goroutine of its
// own and is done without holding the lock. Conflicts owns those goroutines:
// Stop cancels them and Stopped says when the last has ended. Safe for
// concurrent use.
type Conflicts struct {
	st      store.Store
	now     func() time.Time
	maxSize int64

	// ctx is the parent of every read: a read outlives the request that
	// started it, but not Stop.
	ctx     context.Context
	cancel  context.CancelFunc
	stopped chan struct{} // closed once stopping and no read is left

	mu       sync.Mutex
	cache    map[string]conflictsEntry
	reads    map[conflictsKey]*conflictsRead // in progress
	stopping bool                            // no read starts any more
}

// ConflictsOption configures a Conflicts.
type ConflictsOption func(*Conflicts)

// WithConflictsClock sets the clock of the negative cache.
func WithConflictsClock(now func() time.Time) ConflictsOption {
	return func(c *Conflicts) { c.now = now }
}

// WithConflictsCap sets the largest file read, in bytes.
func WithConflictsCap(n int64) ConflictsOption { return func(c *Conflicts) { c.maxSize = n } }

// NewConflicts returns a Conflicts reading from st.
func NewConflicts(st store.Store, opts ...ConflictsOption) *Conflicts {
	c := &Conflicts{st: st, now: time.Now, maxSize: defaultConflictsCap, stopped: make(chan struct{}),
		cache: map[string]conflictsEntry{}, reads: map[conflictsKey]*conflictsRead{}}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	for _, o := range opts {
		o(c)
	}
	return c
}

var errNoConflicts = errors.New("api: no conflicts file")

// errConflictsStopped is the answer of a read that Stop cancelled or kept
// from starting.
var errConflictsStopped = errors.New("api: conflicts stopped")

// Stop cancels the reads in progress and lets no new one start; cached files
// are still served. It does not wait: Stopped does. It may be called more
// than once.
func (c *Conflicts) Stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopping {
		return
	}
	c.stopping = true
	c.cancel()
	if len(c.reads) == 0 {
		close(c.stopped)
	}
}

// Stopped is closed when Stop has been called and the last read has ended.
func (c *Conflicts) Stopped() <-chan struct{} { return c.stopped }

// get returns the conflicts file of dataset for serving generation gen: the
// highest index generation N <= gen that has a file, and its highest
// revision. The store is read only when gen differs from the cached entry's
// (or a remembered miss has expired); concurrent misses share one read, which
// is not cancelled when one waiting request goes away.
func (c *Conflicts) get(ctx context.Context, dataset string, gen uint64) (*conflictsFile, error) {
	f, r, err := c.cachedOrRead(conflictsKey{dataset, gen})
	if f != nil || err != nil {
		return f, err
	}
	select {
	case <-r.done:
		return r.file, r.err
	case <-ctx.Done():
		return nil, fmt.Errorf("api: conflicts of %s: %w", dataset, ctx.Err())
	}
}

// cachedOrRead returns the cached answer for k (a file or errNoConflicts), or
// else the read to wait for: the one of k in progress, or one it starts.
func (c *Conflicts) cachedOrRead(k conflictsKey) (*conflictsFile, *conflictsRead, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.cache[k.dataset]; ok && e.key == k.gen {
		if e.file != nil {
			return e.file, nil, nil
		}
		if c.now().Before(e.missUntil) {
			return nil, nil, errNoConflicts
		}
	}
	if r := c.reads[k]; r != nil {
		return nil, r, nil
	}
	if c.stopping {
		return nil, nil, errConflictsStopped
	}
	r := &conflictsRead{done: make(chan struct{})}
	c.reads[k] = r
	go c.read(k, r)
	return nil, r, nil
}

// read does r, the read of k: it caches the outcome, hands it to the waiting
// requests and, as the last read after Stop, closes stopped.
func (c *Conflicts) read(k conflictsKey, r *conflictsRead) {
	ctx, cancel := context.WithTimeout(c.ctx, conflictsReadTimeout)
	defer cancel()
	r.file, r.err = c.load(ctx, k.dataset, k.gen)

	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case r.err == nil:
		c.cache[k.dataset] = conflictsEntry{key: k.gen, file: r.file}
	case errors.Is(r.err, errNoConflicts):
		c.cache[k.dataset] = conflictsEntry{key: k.gen, missUntil: c.now().Add(conflictsMissTTL)}
	case c.stopping:
		r.err = fmt.Errorf("%w: %w", errConflictsStopped, r.err)
	}
	delete(c.reads, k)
	close(r.done)
	if c.stopping && len(c.reads) == 0 {
		close(c.stopped)
	}
}

// load lists the dataset's files, chooses one for gen and parses it.
func (c *Conflicts) load(ctx context.Context, dataset string, gen uint64) (*conflictsFile, error) {
	dir := "conflicts/" + dataset + "/"
	names, err := c.st.List(ctx, dir+"gen-")
	if err != nil {
		return nil, fmt.Errorf("api: list conflicts of %s: %w", dataset, err)
	}
	var bestN, bestR uint64
	var bestName string
	for _, n := range names {
		if len(n) <= len(dir) {
			continue
		}
		m := conflictsName.FindStringSubmatch(n[len(dir):])
		if m == nil {
			continue
		}
		g, err := strconv.ParseUint(m[1], 10, 64)
		if err != nil || g > gen {
			continue
		}
		var r uint64
		if m[2] != "" {
			if r, err = strconv.ParseUint(m[2], 10, 64); err != nil {
				continue
			}
		}
		if bestName == "" || g > bestN || g == bestN && r > bestR {
			bestN, bestR, bestName = g, r, n
		}
	}
	if bestName == "" {
		return nil, errNoConflicts
	}
	a, err := c.st.Attrs(ctx, bestName)
	if err != nil {
		return nil, fmt.Errorf("api: %w", err)
	}
	if a.Size > c.maxSize {
		return nil, fmt.Errorf("api: %s is %d bytes, over the %d cap", bestName, a.Size, c.maxSize)
	}
	b, _, err := c.st.Read(ctx, bestName)
	if err != nil {
		return nil, fmt.Errorf("api: read %s: %w", bestName, err)
	}
	if int64(len(b)) > c.maxSize { // replaced between Attrs and Read
		return nil, fmt.Errorf("api: %s is %d bytes, over the %d cap", bestName, len(b), c.maxSize)
	}
	var f conflictsFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("api: parse %s: %w", bestName, err)
	}
	// The object name says which index generation the file belongs to.
	f.Generation, f.revision, f.name = bestN, bestR, bestName
	if f.NRanked == 0 {
		f.NRanked = max(f.Total, len(f.Items))
	}
	return &f, nil
}

type conflictsResponse struct {
	Dataset       string `json:"dataset"`
	Generation    uint64 `json:"generation"`
	Revision      uint64 `json:"revision"`
	Ranking       string `json:"ranking"`
	RankingCommit string `json:"ranking_commit,omitempty"`
	From          string `json:"from,omitempty"`
	To            string `json:"to,omitempty"`
	// Total is the number of conflicts ranked; Listed is how many of the top
	// of them the file holds (the pages run over those).
	Total      int            `json:"total"`
	Listed     int            `json:"listed"`
	Items      []ConflictItem `json:"items"`
	NextCursor *string        `json:"next_cursor"`
}

func (s *server) conflictsHandler(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	fail := func(status int, code, msg, field string) {
		setServerTiming(w, start)
		writeError(w, status, code, msg, field)
	}
	q := r.URL.Query()
	dataset := q.Get("dataset")
	if dataset == "" {
		dataset = datasetCurrent
	}
	if !s.knownDataset(dataset) {
		fail(http.StatusNotFound, "unknown_dataset", fmt.Sprintf("unknown dataset %q", dataset), "dataset")
		return
	}
	info(r).dataset = dataset
	limit := defaultConflictsLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxConflictsLimit {
			fail(http.StatusBadRequest, "bad_limit", fmt.Sprintf("limit must be an integer from 1 to %d", maxConflictsLimit), "limit")
			return
		}
		limit = n
	}
	offset := 0
	if raw := q.Get("cursor"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			fail(http.StatusBadRequest, "bad_cursor", "cursor must be a non-negative integer rank offset", "cursor")
			return
		}
		offset = n
	}
	if s.conflicts == nil {
		fail(http.StatusServiceUnavailable, "not_ready", "conflicts are not available", "")
		return
	}
	snap := s.datasetSnapshot(dataset)
	if snap == nil {
		fail(http.StatusServiceUnavailable, "not_ready", "index is not loaded", "")
		return
	}
	f, err := s.conflicts.get(r.Context(), dataset, snap.Index.Gen)
	switch {
	case errors.Is(err, errNoConflicts):
		fail(http.StatusServiceUnavailable, "not_ready", "no conflicts file for this dataset yet", "")
		return
	case errors.Is(r.Context().Err(), context.Canceled):
		info(r).status = statusClientClosed // the client went away: nothing is written
		return
	case errors.Is(err, errConflictsStopped):
		fail(http.StatusServiceUnavailable, "not_ready", "the server is shutting down", "")
		return
	case err != nil:
		s.log.ErrorContext(r.Context(), "conflicts", "request_id", RequestID(r.Context()), "err", err)
		fail(http.StatusInternalServerError, "internal_error", "internal error", "")
		return
	}
	listed := len(f.Items)
	if offset > listed {
		fail(http.StatusBadRequest, "bad_cursor", fmt.Sprintf("cursor is past the last listed item (%d)", listed), "cursor")
		return
	}
	info(r).generation = f.Generation
	end := min(offset+limit, listed)
	resp := conflictsResponse{Dataset: dataset, Generation: f.Generation, Revision: f.revision, Ranking: f.Ranking, RankingCommit: f.RankingCommit,
		From: f.From, To: f.To, Total: f.NRanked, Listed: listed, Items: f.Items[offset:end]}
	if end < listed {
		next := strconv.Itoa(end)
		resp.NextCursor = &next
	}
	writeTimed(w, start, http.StatusOK, resp)
}
