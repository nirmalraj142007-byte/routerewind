package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/pprof"
	"strconv"
	"strings"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/metrics"
	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
)

// Importing net/http/pprof registers its handlers on http.DefaultServeMux, as
// a side effect that cannot be turned off. Replace that mux, so that nothing
// which ever serves it exposes profiles without the token. This runs after
// pprof's init, because pprof is imported here.
func init() {
	http.DefaultServeMux = http.NewServeMux()
}

const crashDelay = 100 * time.Millisecond

// registerAdmin mounts the admin endpoints. Without a configured token they do
// not exist: every one answers 404.
func (s *server) registerAdmin(handle func(string, http.HandlerFunc)) {
	// Everything else under these paths is a 404 of our own, not the file
	// server's, which drops Cache-Control.
	for _, pattern := range []string{"GET /debug/", "POST /debug/", "GET /admin/", "POST /admin/"} {
		handle(pattern, notFound)
	}
	if s.cfg.AdminToken == "" {
		handle("GET /metrics", notFound)
		handle("POST /metrics", notFound)
		return
	}

	// Comparing digests keeps the comparison constant-time whatever length
	// the caller sends.
	want := sha256.Sum256([]byte(s.cfg.AdminToken))
	admin := func(pattern string, next http.HandlerFunc) {
		handle(pattern, func(w http.ResponseWriter, r *http.Request) {
			token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			got := sha256.Sum256([]byte(token))
			if subtle.ConstantTimeCompare(got[:], want[:]) != 1 || !ok {
				w.Header().Set("WWW-Authenticate", "Bearer")
				writeError(w, http.StatusUnauthorized, "unauthorized", "missing or wrong bearer token", "")
				return
			}
			next(w, r)
		})
	}

	admin("GET /metrics", s.metricsJSON)
	admin("GET /debug/pprof/{$}", pprof.Index)
	admin("GET /debug/pprof/cmdline", pprof.Cmdline)
	admin("GET /debug/pprof/profile", pprof.Profile)
	admin("GET /debug/pprof/symbol", pprof.Symbol)
	admin("POST /debug/pprof/symbol", pprof.Symbol)
	admin("GET /debug/pprof/trace", pprof.Trace)
	for _, name := range []string{"heap", "goroutine", "allocs"} {
		admin("GET /debug/pprof/"+name, pprof.Handler(name).ServeHTTP)
	}
	admin("POST /admin/crash", s.crash)
	admin("POST /admin/swap", s.swap)
}

type routeReport struct {
	Count uint64  `json:"count"`
	P50Ms float64 `json:"p50_ms"`
	P95Ms float64 `json:"p95_ms"`
	P99Ms float64 `json:"p99_ms"`
	// The client's errors (499 included) and the server's, counted apart:
	// alerts watch Errors5xx only.
	Errors4xx uint64 `json:"errors_4xx"`
	Errors5xx uint64 `json:"errors_5xx"`
	// The same latencies split by window: "steady" and "swap" (within
	// metrics.SwapGuard of a swap's Store). Undecided requests ended too
	// recently to be in either, so Count is the three together.
	Windows   map[string]windowReport `json:"windows"`
	Undecided uint64                  `json:"undecided"`
}

type windowReport struct {
	Count uint64  `json:"count"`
	P50Ms float64 `json:"p50_ms"`
	P95Ms float64 `json:"p95_ms"`
	P99Ms float64 `json:"p99_ms"`
}

type metricsResponse struct {
	Routes        map[string]routeReport `json:"routes"`
	Runtime       metrics.RuntimeStats   `json:"runtime"`
	Generation    uint64                 `json:"generation"`
	FreshnessLagS *int64                 `json:"freshness_lag_s"` // null before a generation loads
	Stale         bool                   `json:"stale"`
	Swaps         uint64                 `json:"swaps"`
}

func (s *server) metricsJSON(w http.ResponseWriter, _ *http.Request) {
	resp := metricsResponse{Routes: map[string]routeReport{}, Runtime: metrics.ReadRuntime()}
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
	for route, st := range s.routes {
		n := st.latency.Count()
		if n == 0 {
			continue
		}
		undecided := s.windows.Undecided(&st.split) // settles, so read it first
		window := func(h *metrics.Histogram) windowReport {
			return windowReport{
				Count: h.Count(),
				P50Ms: ms(h.Quantile(0.50)),
				P95Ms: ms(h.Quantile(0.95)),
				P99Ms: ms(h.Quantile(0.99)),
			}
		}
		resp.Routes[route] = routeReport{
			Windows:   map[string]windowReport{"steady": window(&st.split.Steady), "swap": window(&st.split.Swap)},
			Undecided: undecided,
			Count:     n,
			P50Ms:     ms(st.latency.Quantile(0.50)),
			P95Ms:     ms(st.latency.Quantile(0.95)),
			P99Ms:     ms(st.latency.Quantile(0.99)),
			Errors4xx: st.errors4xx.Load(),
			Errors5xx: st.errors5xx.Load(),
		}
	}
	if g, ok := s.ready.(generations); ok {
		resp.Swaps = g.Swaps()
		if snap := g.Snapshot(); snap != nil {
			lag := int64(s.freshnessLag(snap.Index) / time.Second)
			resp.Generation, resp.FreshnessLagS, resp.Stale = snap.Index.Gen, &lag, s.stale(snap.Index)
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// current is the serving index, or nil before one is loaded.
func (s *server) current() *index.Index {
	if snap := s.snapshot(); snap != nil {
		return snap.Index
	}
	return nil
}

type crashResponse struct {
	Status string `json:"status"`
	Stale  bool   `json:"stale"`
}

// crash ends the process on purpose, for the failure test F7: it answers 202,
// flushes, and exits with status 2 a moment later.
func (s *server) crash(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Confirm string `json:"confirm"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil || req.Confirm != "F7" {
		writeError(w, http.StatusBadRequest, "confirm_required", `body must be {"confirm":"F7"}`, "confirm")
		return
	}
	body, err := json.Marshal(crashResponse{Status: "crashing", Stale: s.stale(s.current())})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to encode response", "")
		return
	}
	s.log.WarnContext(r.Context(), "crash requested", "request_id", RequestID(r.Context()))
	w.Header().Set("Content-Type", "application/json")
	// With a length the answer is complete once flushed, although the process
	// dies before the handler returns.
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write(body)
	_ = http.NewResponseController(w).Flush()
	time.Sleep(crashDelay)
	s.exit(2)
}

type swapResponse struct {
	Generation uint64 `json:"generation"`
	Stale      bool   `json:"stale"`
}

func (s *server) swap(w http.ResponseWriter, r *http.Request) {
	if s.swapper == nil {
		writeError(w, http.StatusServiceUnavailable, "no_poller", "this server has no manifest poller", "")
		return
	}
	running := func() {
		writeError(w, http.StatusConflict, "swap_running", "a swap is already running", "")
	}
	if g, ok := s.ready.(generations); ok && g.Swapping() {
		running()
		return
	}
	if err := s.swapper.Swap(r.Context()); err != nil {
		if errors.Is(err, serve.ErrBusy) {
			running()
			return
		}
		s.log.ErrorContext(r.Context(), "swap", "request_id", RequestID(r.Context()), "err", err)
		writeError(w, http.StatusInternalServerError, "swap_failed", "swap failed; see the server log", "")
		return
	}
	var resp swapResponse
	if ix := s.current(); ix != nil {
		resp = swapResponse{Generation: ix.Gen, Stale: s.stale(ix)}
		info(r).generation = ix.Gen
	}
	writeJSON(w, http.StatusOK, resp)
}
