package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
)

type errorEnvelope struct {
	Error apiError `json:"error"`
}

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Field   string `json:"field,omitempty"`
}

type lookupResponse struct {
	IP         string   `json:"ip"`
	T          string   `json:"t"`
	Dataset    string   `json:"dataset"`
	Prefix     *string  `json:"prefix"`
	Origins    []uint32 `json:"origins"`
	Since      string   `json:"since"`
	Until      string   `json:"until"`
	Gap        bool     `json:"gap"`
	Stale      bool     `json:"stale"`
	PeersSeen  *int     `json:"peers_seen"` // null for a miss
	PeersTotal int      `json:"peers_total"`
	Collector  string   `json:"collector,omitempty"` // left out by /v1/enrich
	Generation uint64   `json:"generation"`
	TimeBasis  string   `json:"time_basis"`
	Semantics  string   `json:"semantics"`
}

const timeBasis = "collector receive time"

// semantics says what an answer means (G11, R78): what the collector's peers
// saw, to the second, when the collector received it; not ground truth.
func semantics(found bool, peersSeen, peersTotal int) string {
	const rest = "; whole-second resolution; " + timeBasis
	switch {
	case !found:
		return fmt.Sprintf("no announcement seen by any of %d peers", peersTotal) + rest
	case peersSeen == 0:
		return fmt.Sprintf("announced; how many of %d peers saw it is not recorded in this generation", peersTotal) + rest
	}
	return fmt.Sprintf("announced as seen by %d of %d peers", peersSeen, peersTotal) + rest
}

func writeError(w http.ResponseWriter, status int, code, msg, field string) {
	body, err := json.Marshal(errorEnvelope{
		Error: apiError{Code: code, Message: msg, Field: field},
	})
	if err != nil {
		http.Error(w, `{"error":{"code":"internal_error","message":"marshal error"}}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func setServerTiming(w http.ResponseWriter, start time.Time) {
	ms := float64(time.Since(start).Nanoseconds()) / 1e6
	w.Header().Set("Server-Timing", fmt.Sprintf("app;dur=%.2f", ms))
}

func (s *server) lookup(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	fail := func(status int, code, msg, field string) {
		setServerTiming(w, start)
		writeError(w, status, code, msg, field)
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
	defer cancel()

	q := r.URL.Query()
	dataset := q.Get("dataset")
	if dataset == "" {
		dataset = "current"
	}
	if !s.knownDataset(dataset) {
		fail(http.StatusNotFound, "unknown_dataset", fmt.Sprintf("unknown dataset %q", dataset), "dataset")
		return
	}
	info(r).dataset = dataset

	ip, msg := parseIP(q.Get("ip"))
	if msg != "" {
		fail(http.StatusBadRequest, "bad_ip", msg, "ip")
		return
	}

	tSec, err := parseTimeParam(q.Get("t"))
	if err != nil {
		fail(http.StatusBadRequest, "bad_t", badTime, "t")
		return
	}

	snap := s.datasetSnapshot(dataset)
	if snap == nil {
		fail(http.StatusServiceUnavailable, "not_ready", "index is not loaded", "")
		return
	}
	ix := snap.Index
	info(r).generation = ix.Gen

	if err := ctx.Err(); err != nil {
		fail(http.StatusServiceUnavailable, "timeout", "request cancelled or timed out", "")
		return
	}

	w.Header().Set("X-Generation", strconv.FormatUint(ix.Gen, 10))

	res, err := ix.Lookup(ip, tSec)
	if err != nil {
		if errors.Is(err, index.ErrOutsideWindow) {
			fail(http.StatusUnprocessableEntity, "outside_window", outsideWindow(ix, tSec), "t")
			return
		}
		fail(http.StatusBadRequest, "bad_ip", "invalid ip address", "ip")
		return
	}

	resp := s.answer(ix, s.peersTotal(snap), res, ip, tSec, dataset, s.datasetStale(dataset, ix))
	resp.Collector = s.cfg.Collector
	writeTimed(w, start, http.StatusOK, resp)
}

// peersTotal is the peer count of snap's dataset: its own (Meta.PeersTotal),
// else, for a segment that records none, the configured RR_PEERS_TOTAL.
func (s *server) peersTotal(snap *serve.Snapshot) int {
	if snap.Meta.PeersTotal > 0 {
		return snap.Meta.PeersTotal
	}
	return s.cfg.PeersTotal
}

// answer is the body for one lookup of ip at tSec in ix, a dataset of peers
// peers, without collector.
func (s *server) answer(ix *index.Index, peers int, res index.Result, ip netip.Addr, tSec int64, dataset string, stale bool) lookupResponse {
	resp := lookupResponse{
		IP:         ip.String(),
		T:          rfc3339(tSec),
		Dataset:    dataset,
		Origins:    []uint32{},
		Gap:        res.Gap,
		Stale:      stale,
		PeersTotal: peers,
		Generation: ix.Gen,
		TimeBasis:  timeBasis,
		Semantics:  semantics(false, 0, peers),
	}
	if res.Found {
		pfx := res.Prefix.String()
		resp.Prefix = &pfx
		// A hit is seen by at least one peer. 0 comes only from a segment
		// written before peers_seen existed (format version 1 or 2):
		// unknown, so null rather than a false 0.
		seen := int(res.PeersSeen)
		if seen > 0 {
			resp.PeersSeen = &seen
		}
		resp.Semantics = semantics(true, seen, peers)
		if res.Origins != nil {
			resp.Origins = res.Origins
		}
		resp.Since = rfc3339(res.Since)
		resp.Until = rfc3339(res.Until)
	}
	return resp
}

// parseIP parses an IPv4 (or IPv4-mapped) address. On failure it returns the
// message of the bad_ip error.
func parseIP(raw string) (netip.Addr, string) {
	ip, err := netip.ParseAddr(raw)
	if err != nil {
		return netip.Addr{}, "ip must be a valid IPv4 address (only IPv4 is indexed)"
	}
	ip = ip.Unmap()
	if !ip.Is4() {
		return netip.Addr{}, "only IPv4 addresses are indexed"
	}
	return ip, ""
}

const badTime = "t must be RFC 3339 or integer Unix seconds"

func rfc3339(sec int64) string { return time.Unix(sec, 0).UTC().Format(time.RFC3339) }

func outsideWindow(ix *index.Index, tSec int64) string {
	return fmt.Sprintf("t=%s is outside the index window [%s, %s)", rfc3339(tSec), rfc3339(ix.Base), rfc3339(ix.End))
}

func parseTimeParam(raw string) (int64, error) {
	if raw == "" {
		return 0, errors.New("empty t")
	}
	if sec, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return sec, nil
	}
	if tm, err := time.Parse(time.RFC3339, raw); err == nil {
		return tm.Unix(), nil
	}
	return 0, errors.New("invalid time")
}
