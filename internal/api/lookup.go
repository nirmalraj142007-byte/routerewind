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

	"github.com/nirmalraj142007-byte/routerewind/internal/config"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
)

type indexLoader interface {
	Load() *index.Index
}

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
	PeersSeen  *int     `json:"peers_seen"`
	PeersTotal int      `json:"peers_total"`
	Collector  string   `json:"collector"`
	Generation uint64   `json:"generation"`
	TimeBasis  string   `json:"time_basis"`
}

const timeBasis = "collector receive time"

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

func lookupHandler(cfg config.Config, ready Readiness) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		fail := func(status int, code, msg, field string) {
			setServerTiming(w, start)
			writeError(w, status, code, msg, field)
		}

		ctx, cancel := context.WithTimeout(r.Context(), cfg.RequestTimeout)
		defer cancel()

		q := r.URL.Query()
		dataset := q.Get("dataset")
		if dataset == "" {
			dataset = "current"
		}
		if dataset != "current" {
			fail(http.StatusNotFound, "unknown_dataset", fmt.Sprintf("unknown dataset %q", dataset), "dataset")
			return
		}

		ip, err := netip.ParseAddr(q.Get("ip"))
		if err != nil {
			fail(http.StatusBadRequest, "bad_ip", "ip must be a valid IPv4 address (only IPv4 is indexed)", "ip")
			return
		}
		ip = ip.Unmap()
		if !ip.Is4() {
			fail(http.StatusBadRequest, "bad_ip", "only IPv4 addresses are indexed", "ip")
			return
		}

		tSec, err := parseTimeParam(q.Get("t"))
		if err != nil {
			fail(http.StatusBadRequest, "bad_t", "t must be RFC 3339 or integer Unix seconds", "t")
			return
		}

		var ix *index.Index
		if loader, ok := ready.(indexLoader); ok {
			ix = loader.Load()
		}
		if ix == nil {
			fail(http.StatusServiceUnavailable, "not_ready", "index is not loaded", "")
			return
		}

		if err := ctx.Err(); err != nil {
			fail(http.StatusServiceUnavailable, "timeout", "request cancelled or timed out", "")
			return
		}

		w.Header().Set("X-Generation", strconv.FormatUint(ix.Gen, 10))
		tStr := time.Unix(tSec, 0).UTC().Format(time.RFC3339)

		res, err := ix.Lookup(ip, tSec)
		if err != nil {
			if errors.Is(err, index.ErrOutsideWindow) {
				msg := fmt.Sprintf("t=%s is outside the index window [%s, %s)",
					tStr,
					time.Unix(ix.Base, 0).UTC().Format(time.RFC3339),
					time.Unix(ix.End, 0).UTC().Format(time.RFC3339),
				)
				fail(http.StatusUnprocessableEntity, "outside_window", msg, "t")
				return
			}
			fail(http.StatusBadRequest, "bad_ip", "invalid ip address", "ip")
			return
		}

		resp := lookupResponse{
			IP:         ip.String(),
			T:          tStr,
			Dataset:    dataset,
			Origins:    []uint32{},
			Gap:        res.Gap,
			Stale:      false,
			PeersSeen:  nil, // TODO(phase-12): populate from Result.PeersSeen once KindPeersSeen is enabled
			PeersTotal: cfg.PeersTotal,
			Collector:  cfg.Collector,
			Generation: ix.Gen,
			TimeBasis:  timeBasis,
		}
		if res.Found {
			pfx := res.Prefix.String()
			resp.Prefix = &pfx
			if res.Origins != nil {
				resp.Origins = res.Origins
			}
			resp.Since = time.Unix(res.Since, 0).UTC().Format(time.RFC3339)
			resp.Until = time.Unix(res.Until, 0).UTC().Format(time.RFC3339)
		}

		body, err := json.Marshal(resp)
		if err != nil {
			fail(http.StatusInternalServerError, "internal_error", "failed to encode response", "")
			return
		}
		setServerTiming(w, start)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}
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
