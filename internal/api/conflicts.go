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
	// maxConflictsFile caps what is read and held per dataset.
	maxConflictsFile = 32 << 20
)

var conflictsGenName = regexp.MustCompile(`^gen-(\d+)\.json$`)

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
	Evidence        json.RawMessage `json:"evidence,omitempty"`
}

// conflictsFile is conflicts/<dataset>/gen-<N>.json, written by rrtool.
type conflictsFile struct {
	Generation uint64         `json:"generation"`
	Ranking    string         `json:"ranking"`
	From       string         `json:"from,omitempty"` // the window the conflicts were found in
	To         string         `json:"to,omitempty"`
	Total      int            `json:"total"`
	Items      []ConflictItem `json:"items"`
}

type conflictsEntry struct {
	key  uint64 // what the entry is valid for (see Conflicts.get)
	file *conflictsFile
}

// Conflicts reads conflicts/<dataset>/gen-<N>.json from a store, once per
// generation, and keeps the parsed file. Safe for concurrent use.
type Conflicts struct {
	st store.Store

	mu    sync.Mutex
	cache map[string]conflictsEntry
}

// NewConflicts returns a Conflicts reading from st.
func NewConflicts(st store.Store) *Conflicts {
	return &Conflicts{st: st, cache: map[string]conflictsEntry{}}
}

// get returns the file of dataset with the highest generation number N, and
// reads the store only when key differs from the key of the cached one. key is
// the serving generation of "current" (so a newer file is found after a swap)
// or 0 (a fixed dataset). The file's generation need not equal the serving
// one: a file computed from an older or other window is served as it is, with
// its own generation and window in the answer.
func (c *Conflicts) get(ctx context.Context, dataset string, key uint64) (*conflictsFile, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.cache[dataset]; ok && e.key == key {
		return e.file, nil
	}
	names, err := c.st.List(ctx, "conflicts/"+dataset+"/gen-")
	if err != nil {
		return nil, fmt.Errorf("api: list conflicts of %s: %w", dataset, err)
	}
	var best uint64
	var bestName string
	for _, n := range names {
		m := conflictsGenName.FindStringSubmatch(n[len("conflicts/"+dataset+"/"):])
		if m == nil {
			continue
		}
		g, err := strconv.ParseUint(m[1], 10, 64)
		if err == nil && (bestName == "" || g > best) {
			best, bestName = g, n
		}
	}
	if bestName == "" {
		return nil, errNoConflicts
	}
	if a, err := c.st.Attrs(ctx, bestName); err != nil {
		return nil, fmt.Errorf("api: %w", err)
	} else if a.Size > maxConflictsFile {
		return nil, fmt.Errorf("api: %s is %d bytes, over the %d cap", bestName, a.Size, maxConflictsFile)
	}
	b, _, err := c.st.Read(ctx, bestName)
	if err != nil {
		return nil, fmt.Errorf("api: read %s: %w", bestName, err)
	}
	var f conflictsFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("api: parse %s: %w", bestName, err)
	}
	if f.Generation == 0 {
		f.Generation = best
	}
	f.Total = len(f.Items)
	c.cache[dataset] = conflictsEntry{key: key, file: &f}
	return &f, nil
}

var errNoConflicts = errors.New("api: no conflicts file")

type conflictsResponse struct {
	Dataset    string         `json:"dataset"`
	Generation uint64         `json:"generation"`
	Ranking    string         `json:"ranking"`
	From       string         `json:"from,omitempty"`
	To         string         `json:"to,omitempty"`
	Total      int            `json:"total"`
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
	if dataset != datasetCurrent && dataset != datasetIncident {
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
	var key uint64
	if dataset == datasetCurrent {
		if snap := s.snapshot(); snap != nil {
			key = snap.Index.Gen
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	f, err := s.conflicts.get(ctx, dataset, key)
	switch {
	case errors.Is(err, errNoConflicts):
		fail(http.StatusServiceUnavailable, "not_ready", "no conflicts file for this dataset yet", "")
		return
	case err != nil:
		s.log.ErrorContext(r.Context(), "conflicts", "request_id", RequestID(r.Context()), "err", err)
		fail(http.StatusInternalServerError, "internal_error", "internal error", "")
		return
	}
	if offset > f.Total {
		fail(http.StatusBadRequest, "bad_cursor", fmt.Sprintf("cursor is past the last item (total %d)", f.Total), "cursor")
		return
	}
	info(r).generation = f.Generation
	end := min(offset+limit, f.Total)
	resp := conflictsResponse{Dataset: dataset, Generation: f.Generation, Ranking: f.Ranking, From: f.From, To: f.To, Total: f.Total, Items: f.Items[offset:end]}
	if end < f.Total {
		next := strconv.Itoa(end)
		resp.NextCursor = &next
	}
	writeTimed(w, start, http.StatusOK, resp)
}
