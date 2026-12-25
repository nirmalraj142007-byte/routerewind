// Package api provides the RouteRewind HTTP handler, server construction and
// lifecycle management.
package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/config"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/metrics"
	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
)

// ErrShutdown is returned (wrapped) by Run when graceful shutdown fails.
var ErrShutdown = errors.New("api: shutdown failed")

// Server timeouts. See NewHTTPServer.
const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 10 * time.Second
	writeTimeout      = 30 * time.Second
	idleTimeout       = 60 * time.Second
	maxHeaderBytes    = 1 << 16
)

// staleAfter is the worst-case freshness lag of the batch pipeline (blueprint
// §5, R36). Data that ends longer ago than this is stale.
const staleAfter = 7*time.Hour + 5*time.Minute

// statusClientClosed is logged, never sent, when the client went away before
// the answer was ready.
const statusClientClosed = 499

// Readiness reports whether the server can answer queries. A Readiness that
// also holds generations (serve.Holder) is what the query endpoints answer
// from; any other leaves them 503.
type Readiness interface {
	Ready() (ready, degraded bool, generation uint64)
}

// generations is the part of serve.Holder the handlers read.
type generations interface {
	Snapshot() *serve.Snapshot
	Swaps() uint64
	Swapping() bool
}

// NotReady is a Readiness that is never ready. It is used until a data
// generation has been loaded.
type NotReady struct{}

// Ready implements Readiness.
func (NotReady) Ready() (ready, degraded bool, generation uint64) { return false, false, 0 }

type readyBody struct {
	Ready      bool   `json:"ready"`
	Degraded   bool   `json:"degraded"`
	Generation uint64 `json:"generation"`
}

const notBuiltPage = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>RouteRewind</title></head>
<body><h1>RouteRewind: console not built</h1>
<p>Run <code>make web</code> to build the frontend.</p></body></html>
`

type lookupFunc func(netip.Addr, int64) (index.Result, error)

type server struct {
	cfg     config.Config
	log     *slog.Logger
	ready   Readiness
	now     func() time.Time
	swapper serve.Swapper
	exit    func(code int)
	// serverVersion is the git SHA of this binary, for /v1/meta.
	serverVersion string
	lookupOf      func(*index.Index) lookupFunc // replaced in tests to slow lookups down

	// incident serves dataset=incident-2018; nil when none was given.
	incident  generations
	conflicts *Conflicts

	// route -> stats. Filled while the handler is built, read-only after.
	routes map[string]*routeStats
	// windows files each request's latency under steady or swap.
	windows *metrics.SwapWindows
}

type routeStats struct {
	latency   metrics.Histogram
	split     metrics.SplitHistogram
	errors4xx atomic.Uint64
	errors5xx atomic.Uint64
}

// Option changes a dependency of the handler.
type Option func(*server)

// WithClock sets the clock that freshness and staleness are measured against.
func WithClock(now func() time.Time) Option { return func(s *server) { s.now = now } }

// WithSwapper sets what POST /admin/swap calls. Without one it answers 503.
func WithSwapper(sw serve.Swapper) Option { return func(s *server) { s.swapper = sw } }

// WithServerVersion sets the git SHA /v1/meta reports as server_version.
func WithServerVersion(sha string) Option { return func(s *server) { s.serverVersion = sha } }

// WithIncident sets the holder of the incident-2018 dataset: a segment loaded
// once at startup. Without one the dataset is unknown (404).
func WithIncident(h generations) Option { return func(s *server) { s.incident = h } }

// WithConflicts sets where GET /v1/conflicts reads its files from. Without
// one the endpoint answers 503.
func WithConflicts(c *Conflicts) Option { return func(s *server) { s.conflicts = c } }

// WithExit sets what POST /admin/crash calls instead of os.Exit.
func WithExit(exit func(code int)) Option { return func(s *server) { s.exit = exit } }

// NewHandler returns the root HTTP handler. static is the root of the built
// frontend (the directory containing index.html); it may be empty.
func NewHandler(cfg config.Config, log *slog.Logger, ready Readiness, static fs.FS, opts ...Option) http.Handler {
	s := &server{
		cfg:      cfg,
		log:      log,
		ready:    ready,
		now:      time.Now,
		exit:     os.Exit,
		lookupOf: func(ix *index.Index) lookupFunc { return ix.Lookup },
		routes:   map[string]*routeStats{unmatchedRoute: {}},
	}
	for _, o := range opts {
		o(s)
	}
	s.windows = metrics.NewSwapWindows(s.now)
	if h, ok := ready.(interface{ OnSwap(func()) }); ok {
		h.OnSwap(s.windows.Swapped)
	}

	mux := http.NewServeMux()
	handle := func(pattern string, h http.HandlerFunc) {
		if route := routeOf(pattern); s.routes[route] == nil {
			s.routes[route] = &routeStats{}
		}
		mux.HandleFunc(pattern, h)
	}

	handle("GET /v1/lookup", s.lookup)
	handle("POST /v1/enrich", s.enrich)
	handle("GET /v1/enrich", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use POST", "")
	})
	handle("GET /v1/meta", s.meta)
	handle("GET /v1/conflicts", s.conflictsHandler)
	// Unknown API paths must not fall through to the file server, whose 404
	// drops Cache-Control.
	handle("GET /v1/", notFound)
	s.registerAdmin(handle)

	handle("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte("ok"))
	})
	handle("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		isReady, degraded, gen := ready.Ready()
		w.Header().Set("Cache-Control", "no-store")
		status := http.StatusOK
		if !isReady {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, readyBody{Ready: isReady, Degraded: degraded, Generation: gen})
	})

	if _, err := fs.Stat(static, "index.html"); err != nil {
		handle("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(notBuiltPage))
		})
	}
	handle("GET /", http.FileServerFS(static).ServeHTTP)

	return requestID(s.accessLog(securityHeaders(mux)))
}

func notFound(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusNotFound, "not_found", "no such endpoint", "")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	writeTimed(w, time.Time{}, status, v)
}

// writeTimed is writeJSON with a Server-Timing header for the time since
// start, encoding included, unless start is zero.
func writeTimed(w http.ResponseWriter, start time.Time, status int, v any) {
	body, err := json.Marshal(v)
	if !start.IsZero() {
		setServerTiming(w, start)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to encode response", "")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// snapshot returns the serving generation, or nil before one is loaded.
func (s *server) snapshot() *serve.Snapshot {
	if g, ok := s.ready.(generations); ok {
		return g.Snapshot()
	}
	return nil
}

// Dataset names of /v1/lookup, /v1/enrich and /v1/conflicts.
const (
	datasetCurrent  = "current"
	datasetIncident = "incident-2018"
)

// knownDataset reports whether name is a dataset this server answers for. The
// incident dataset is known only when its segment was loaded at startup.
func (s *server) knownDataset(name string) bool {
	return name == datasetCurrent || name == datasetIncident && s.incident != nil
}

// datasetSnapshot is the serving generation of a known dataset, nil before
// one is loaded.
func (s *server) datasetSnapshot(name string) *serve.Snapshot {
	if name == datasetIncident && s.incident != nil {
		return s.incident.Snapshot()
	}
	return s.snapshot()
}

// datasetStale: the incident dataset is a fixed past window and is never
// stale; current is stale when older than the pipeline's worst case.
func (s *server) datasetStale(name string, ix *index.Index) bool {
	return name != datasetIncident && s.stale(ix)
}

// freshnessLag is how long ago the data of ix ends.
func (s *server) freshnessLag(ix *index.Index) time.Duration {
	return s.now().Sub(time.Unix(ix.End, 0))
}

// stale reports whether the data of ix is older than the pipeline's worst
// case. With no data at all it is false: there is nothing to be old.
func (s *server) stale(ix *index.Index) bool {
	return ix != nil && s.freshnessLag(ix) > staleAfter
}

// NewHTTPServer returns an *http.Server listening on cfg.Addr with
// conservative timeouts.
func NewHTTPServer(cfg config.Config, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              cfg.Addr,
		Handler:           h,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
	}
}

// Run serves srv until ctx is cancelled or the listener fails, then shuts
// down: it stops accepting and gives in-flight requests up to
// serve.DrainTimeout to finish, then runs the steps in after in order
// (serve.Shutdown). It returns nil after a clean shutdown, or an error if the
// listener or a step failed.
func Run(ctx context.Context, srv *http.Server, log *slog.Logger, after ...serve.Step) error {
	if srv.ErrorLog == nil {
		srv.ErrorLog = slog.NewLogLogger(log.Handler(), slog.LevelError)
	}

	// The serve goroutine is owned by Run: Run always waits for it to exit
	// before returning.
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	log.InfoContext(ctx, "server starting", "addr", srv.Addr)

	shutdown := func() error {
		log.Info("shutdown started")
		err := serve.Shutdown(context.WithoutCancel(ctx), append([]serve.Step{serve.DrainStep(srv)}, after...)...)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrShutdown, err)
		}
		return nil
	}
	select {
	case err := <-serveErr:
		return errors.Join(fmt.Errorf("api: listen %s: %w", srv.Addr, err), shutdown())
	case <-ctx.Done():
	}

	shutdownErr := shutdown()
	if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return errors.Join(fmt.Errorf("api: serve: %w", err), shutdownErr)
	}
	if shutdownErr != nil {
		return shutdownErr
	}
	log.Info("shutdown complete")
	return nil
}

type (
	ctxKey  struct{}
	infoKey struct{}
)

// requestInfo is what a handler tells the access log about its request.
type requestInfo struct {
	generation uint64 // the generation that answered
	dataset    string
	status     int // overrides the written status (statusClientClosed)
}

// info returns the requestInfo of r. Outside the middleware it returns one
// that nobody reads.
func info(r *http.Request) *requestInfo {
	if in, ok := r.Context().Value(infoKey{}).(*requestInfo); ok {
		return in
	}
	return &requestInfo{}
}

// RequestID returns the request ID stored in ctx by the middleware, or "".
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(ctxKey{}).(string)
	return id
}

func newRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never returns an error
	return hex.EncodeToString(b[:])
}

func requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := newRequestID()
		w.Header().Set("X-Request-ID", id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, id)))
	})
}

// securityHeaders sets the security headers and forbids caching of API and
// admin answers. No Access-Control-* header is ever set: the API is
// same-origin only.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'")
		if p := r.URL.Path; p == "/metrics" || strings.HasPrefix(p, "/v1/") ||
			strings.HasPrefix(p, "/admin/") || strings.HasPrefix(p, "/debug/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// unmatchedRoute is the route of a request no pattern matches.
const unmatchedRoute = "unmatched"

// routeOf is the path of a mux pattern, without method and {$}.
func routeOf(pattern string) string {
	if _, path, ok := strings.Cut(pattern, " "); ok {
		pattern = path
	}
	if pattern == "" {
		return unmatchedRoute
	}
	return strings.TrimSuffix(pattern, "{$}")
}

// accessLog logs every request and records its latency under its route. It
// logs the path only: never the query or a header, so no token reaches a log.
func (s *server) accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		_, _, gen := s.ready.Ready()
		in := &requestInfo{generation: gen}
		r = r.WithContext(context.WithValue(r.Context(), infoKey{}, in))
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)

		took := time.Since(start)
		status := rec.status
		switch {
		case in.status != 0:
			status = in.status
		case status == 0:
			status = http.StatusOK
		}
		route := routeOf(r.Pattern) // the mux has set Pattern on this r
		st := s.routes[route]
		if st == nil {
			st = s.routes[unmatchedRoute]
		}
		st.latency.Observe(took)
		s.windows.Observe(&st.split, took)
		switch {
		case status >= http.StatusInternalServerError:
			st.errors5xx.Add(1)
		case status >= http.StatusBadRequest:
			st.errors4xx.Add(1)
		}

		attrs := []slog.Attr{
			slog.String("request_id", RequestID(r.Context())),
			slog.String("method", r.Method),
			slog.String("route", route),
			slog.String("path", r.URL.Path),
			slog.Int("status", status),
			slog.Float64("duration_ms", float64(took.Microseconds())/1000),
			slog.Uint64("generation", in.generation),
		}
		if in.dataset != "" {
			attrs = append(attrs, slog.String("dataset", in.dataset))
		}
		s.log.LogAttrs(r.Context(), slog.LevelInfo, "http request", attrs...)
	})
}
