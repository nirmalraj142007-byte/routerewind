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
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/config"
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
	shutdownTimeout   = 10 * time.Second
)

// Readiness reports whether the server can answer queries.
type Readiness interface {
	Ready() (ready, degraded bool, generation uint64)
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

// NewHandler returns the root HTTP handler. static is the root of the built
// frontend (the directory containing index.html); it may be empty.
func NewHandler(cfg config.Config, log *slog.Logger, ready Readiness, static fs.FS) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/lookup", lookupHandler(cfg, ready))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		isReady, degraded, gen := ready.Ready()
		body, err := json.Marshal(readyBody{Ready: isReady, Degraded: degraded, Generation: gen})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "internal error", "")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if isReady {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_, _ = w.Write(body)
	})

	if _, err := fs.Stat(static, "index.html"); err != nil {
		mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(notBuiltPage))
		})
	}
	mux.Handle("GET /", http.FileServerFS(static))

	return requestID(accessLog(log, securityHeaders(mux)))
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

// Run serves srv until ctx is cancelled, then shuts it down gracefully,
// giving in-flight requests up to 10 s to finish. It returns nil after a
// clean shutdown, or an error if the listener fails or shutdown times out.
func Run(ctx context.Context, srv *http.Server, log *slog.Logger) error {
	if srv.ErrorLog == nil {
		srv.ErrorLog = slog.NewLogLogger(log.Handler(), slog.LevelError)
	}

	// The serve goroutine is owned by Run: Run always waits for it to exit
	// before returning.
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	log.InfoContext(ctx, "server starting", "addr", srv.Addr)

	select {
	case err := <-serveErr:
		return fmt.Errorf("api: listen %s: %w", srv.Addr, err)
	case <-ctx.Done():
	}

	log.Info("shutdown started")
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	shutdownErr := srv.Shutdown(shutdownCtx)
	if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("api: serve: %w", err)
	}
	if shutdownErr != nil {
		_ = srv.Close()
		return fmt.Errorf("%w: %w", ErrShutdown, shutdownErr)
	}
	log.Info("shutdown complete")
	return nil
}

type ctxKey struct{}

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

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'")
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

func accessLog(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		log.LogAttrs(r.Context(), slog.LevelInfo, "http request",
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", rec.status),
			slog.Float64("duration_ms", float64(time.Since(start).Microseconds())/1000),
			slog.String("request_id", RequestID(r.Context())),
		)
	})
}
