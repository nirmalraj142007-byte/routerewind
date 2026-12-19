package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"runtime"
	"strconv"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
)

// Limits of POST /v1/enrich (R24, R30).
const (
	maxEnrichBody  = 1 << 20
	maxEnrichPairs = 10_000
	// enrichStride is the pairs per worker wanted, and how many lookups a
	// worker does between two looks at the context.
	enrichStride = 1024
)

var errTooManyPairs = errors.New("api: too many pairs")

type enrichRequest struct {
	Dataset string
	Pairs   []enrichPair
}

type enrichPair struct {
	IP string          `json:"ip"`
	T  json.RawMessage `json:"t"` // RFC 3339 string, or Unix seconds as number or string
}

type enrichResponse struct {
	Generation uint64           `json:"generation"`
	Stale      bool             `json:"stale"`
	Results    []lookupResponse `json:"results"`
}

type enrichQuery struct {
	ip netip.Addr
	t  int64
}

// parseEnrich decodes {"dataset": ..., "pairs": [...]}. It walks the pairs
// array element by element and stops at the first one over maxEnrichPairs, so
// the cap holds before that many are ever allocated. Unknown fields,
// repeated "pairs" and trailing data are errors.
func parseEnrich(r io.Reader) (enrichRequest, error) {
	var req enrichRequest
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	delim := func(want json.Delim) error {
		tok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("api: enrich body: %w", err)
		}
		if tok != want {
			return fmt.Errorf("api: enrich body: want %v, got %v", want, tok)
		}
		return nil
	}

	if err := delim('{'); err != nil {
		return req, err
	}
	havePairs := false
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return req, fmt.Errorf("api: enrich body: %w", err)
		}
		switch key {
		case "dataset":
			if err := dec.Decode(&req.Dataset); err != nil {
				return req, fmt.Errorf("api: enrich body: dataset: %w", err)
			}
		case "pairs":
			if havePairs {
				return req, errors.New("api: enrich body: pairs given twice")
			}
			havePairs = true
			if err := delim('['); err != nil {
				return req, err
			}
			for dec.More() {
				if len(req.Pairs) == maxEnrichPairs {
					return req, errTooManyPairs
				}
				var p enrichPair
				if err := dec.Decode(&p); err != nil {
					return req, fmt.Errorf("api: enrich body: pairs[%d]: %w", len(req.Pairs), err)
				}
				req.Pairs = append(req.Pairs, p)
			}
			if err := delim(']'); err != nil {
				return req, err
			}
		default:
			return req, fmt.Errorf("api: enrich body: unknown field %q", key)
		}
	}
	if err := delim('}'); err != nil {
		return req, err
	}
	// Reading to EOF also lets the server notice a client that goes away.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		if err != nil {
			return req, fmt.Errorf("api: enrich body: after the object: %w", err)
		}
		return req, errors.New("api: enrich body: data after the object")
	}
	if !havePairs {
		return req, errors.New("api: enrich body: no pairs")
	}
	return req, nil
}

func parsePairTime(raw json.RawMessage) (int64, error) {
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return 0, fmt.Errorf("api: t: %w", err)
		}
		return parseTimeParam(s)
	}
	sec, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("api: t: %w", err)
	}
	return sec, nil
}

// enrichQueries checks the pairs in order against ix. The first bad one is
// returned as the error to send.
func enrichQueries(ix *index.Index, pairs []enrichPair) ([]enrichQuery, int, *apiError) {
	qs := make([]enrichQuery, len(pairs))
	bad := func(status int, code, msg string, i int, field string) ([]enrichQuery, int, *apiError) {
		return nil, status, &apiError{Code: code, Message: msg, Field: fmt.Sprintf("pairs[%d].%s", i, field)}
	}
	for i, p := range pairs {
		ip, msg := parseIP(p.IP)
		if msg != "" {
			return bad(http.StatusBadRequest, "bad_ip", msg, i, "ip")
		}
		t, err := parsePairTime(p.T)
		if err != nil {
			return bad(http.StatusBadRequest, "bad_t", badTime, i, "t")
		}
		if t < ix.Base || t >= ix.End {
			return bad(http.StatusUnprocessableEntity, "outside_window", outsideWindow(ix, t), i, "t")
		}
		qs[i] = enrichQuery{ip, t}
	}
	return qs, 0, nil
}

// lookupAll answers qs with min(GOMAXPROCS, ceil(n/1024)) workers, each
// writing its own range of the results, so none needs a lock. A worker looks
// at ctx every 1,024 pairs and stops when it is done. All workers have exited
// when lookupAll returns.
func (s *server) lookupAll(ctx context.Context, ix *index.Index, peers int, qs []enrichQuery, dataset string, stale bool) ([]lookupResponse, error) {
	results := make([]lookupResponse, len(qs))
	if len(qs) == 0 {
		return results, nil
	}
	workers := min(runtime.GOMAXPROCS(0), (len(qs)+enrichStride-1)/enrichStride)
	per := (len(qs) + workers - 1) / workers
	lookup := s.lookupOf(ix)

	g, ctx := errgroup.WithContext(ctx)
	for lo := 0; lo < len(qs); lo += per {
		hi := min(lo+per, len(qs))
		g.Go(func() error {
			for i := lo; i < hi; i++ {
				if (i-lo)%enrichStride == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				q := qs[i]
				res, err := lookup(q.ip, q.t)
				if err != nil {
					return fmt.Errorf("api: lookup pairs[%d]: %w", i, err)
				}
				results[i] = s.answer(ix, peers, res, q.ip, q.t, dataset, stale)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return results, nil
}

func (s *server) enrich(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	fail := func(status int, code, msg, field string) {
		setServerTiming(w, start)
		writeError(w, status, code, msg, field)
	}
	tooLarge := func() {
		fail(http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("body is over %d bytes", maxEnrichBody), "")
	}
	// gone reports a client that went away: nothing is written, and the log
	// says 499.
	gone := func() bool {
		if !errors.Is(r.Context().Err(), context.Canceled) {
			return false
		}
		info(r).status = statusClientClosed
		return true
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
	defer cancel()

	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		fail(http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json", "")
		return
	}
	// A declared length over the cap is refused before a byte is read;
	// MaxBytesReader holds the cap for a body that declares none.
	if r.ContentLength > maxEnrichBody {
		tooLarge()
		return
	}
	req, err := parseEnrich(http.MaxBytesReader(w, r.Body, maxEnrichBody))
	if err != nil {
		var over *http.MaxBytesError
		switch {
		case errors.As(err, &over):
			tooLarge()
		case errors.Is(err, errTooManyPairs):
			fail(http.StatusUnprocessableEntity, "too_many_pairs", fmt.Sprintf("at most %d pairs", maxEnrichPairs), "pairs")
		case gone():
		default:
			fail(http.StatusBadRequest, "bad_request",
				`body must be {"dataset":"current","pairs":[{"ip":...,"t":...}]} with no other fields`, "")
		}
		return
	}

	if req.Dataset == "" {
		req.Dataset = "current"
	}
	if !s.knownDataset(req.Dataset) {
		fail(http.StatusNotFound, "unknown_dataset", fmt.Sprintf("unknown dataset %q", req.Dataset), "dataset")
		return
	}
	info(r).dataset = req.Dataset

	// One load for the whole request: every pair is answered by the same
	// generation, whatever is swapped in meanwhile.
	snap := s.datasetSnapshot(req.Dataset)
	if snap == nil {
		fail(http.StatusServiceUnavailable, "not_ready", "index is not loaded", "")
		return
	}
	ix := snap.Index
	info(r).generation = ix.Gen

	qs, status, bad := enrichQueries(ix, req.Pairs)
	if bad != nil {
		fail(status, bad.Code, bad.Message, bad.Field)
		return
	}

	stale := s.datasetStale(req.Dataset, ix)
	results, err := s.lookupAll(ctx, ix, s.peersTotal(snap), qs, req.Dataset, stale)
	if gone() {
		return
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		fail(http.StatusServiceUnavailable, "timeout", "request timed out", "")
		return
	case err != nil:
		s.log.ErrorContext(r.Context(), "enrich", "request_id", RequestID(r.Context()), "err", err)
		fail(http.StatusInternalServerError, "internal_error", "internal error", "")
		return
	}

	w.Header().Set("X-Generation", strconv.FormatUint(ix.Gen, 10))
	writeTimed(w, start, http.StatusOK, enrichResponse{Generation: ix.Gen, Stale: stale, Results: results})
}
