package main

// rrtool faultproxy: the injection of failure test F5. An HTTP reverse proxy
// in front of the RouteViews archive that delays every request and answers a
// share of them 503.
//
//	rrtool faultproxy -listen 127.0.0.1:9099 -upstream https://archive.routeviews.org -latency 10s -fail 0.5 [-seed 1] [-fail-match SUBSTRING]
//
// Which requests fail is a function of the seed, the path and how many times
// that path has been asked for, not of the order requests arrive in, so a run
// repeats. A path containing -fail-match fails every time. A failed request is
// answered here: the upstream never sees it.

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"
)

type faultProxy struct {
	latency   time.Duration
	fail      float64
	seed      int64
	failMatch string
	next      http.Handler // the upstream
	log       *slog.Logger

	mu    sync.Mutex
	asked map[string]int // requests per path
}

// fails decides the n-th request (from 1) for path.
func (p *faultProxy) fails(path string, n int) bool {
	if p.failMatch != "" && strings.Contains(path, p.failMatch) {
		return true
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%d\x00%s\x00%d", p.seed, path, n))
	return float64(binary.BigEndian.Uint64(sum[:8])>>11)/(1<<53) < p.fail
}

func (p *faultProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "only GET and HEAD", http.StatusMethodNotAllowed)
		return
	}
	p.mu.Lock()
	p.asked[r.URL.Path]++
	n := p.asked[r.URL.Path]
	p.mu.Unlock()
	fail := p.fails(r.URL.Path, n)
	answer := "forward"
	if fail {
		answer = "503"
	}
	p.log.Info("fault proxy request", "path", r.URL.Path, "request", n, "answer", answer, "delay", p.latency.String())

	t := time.NewTimer(p.latency)
	defer t.Stop()
	select {
	case <-r.Context().Done():
		return
	case <-t.C:
	}
	if fail {
		http.Error(w, "injected failure", http.StatusServiceUnavailable)
		return
	}
	p.next.ServeHTTP(w, r)
}

func newFaultProxy(upstream string, latency time.Duration, fail float64, seed int64, failMatch string, log *slog.Logger) (*faultProxy, error) {
	u, err := url.Parse(upstream)
	if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("faultproxy: -upstream %q: want an http or https URL", upstream)
	}
	if latency < 0 || !(fail >= 0 && fail <= 1) {
		return nil, fmt.Errorf("faultproxy: -latency %v, -fail %v", latency, fail)
	}
	return &faultProxy{
		latency: latency, fail: fail, seed: seed, failMatch: failMatch, log: log, asked: map[string]int{},
		next: &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(u) }},
	}, nil
}

func runFaultProxy(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	var listen, upstream, failMatch string
	var latency time.Duration
	var fail float64
	var seed int64
	fs := flag.NewFlagSet("faultproxy", flag.ContinueOnError)
	fs.StringVar(&listen, "listen", "127.0.0.1:9099", "address to listen on")
	fs.StringVar(&upstream, "upstream", "https://archive.routeviews.org", "server to forward to")
	fs.DurationVar(&latency, "latency", 10*time.Second, "delay added to every request")
	fs.Float64Var(&fail, "fail", 0.5, "share of requests answered 503")
	fs.Int64Var(&seed, "seed", 1, "which requests fail")
	fs.StringVar(&failMatch, "fail-match", "", "paths containing this always fail")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("faultproxy: unexpected arguments %v", fs.Args())
	}
	p, err := newFaultProxy(upstream, latency, fail, seed, failMatch, log)
	if err != nil {
		return err
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", listen)
	if err != nil {
		return fmt.Errorf("faultproxy: %w", err)
	}
	srv := &http.Server{Handler: p, ReadHeaderTimeout: 5 * time.Second}
	if _, err := fmt.Fprintf(stdout, "faultproxy listening on %s -> %s (latency %v, fail %v, seed %d, fail-match %q)\n",
		ln.Addr(), upstream, latency, fail, seed, failMatch); err != nil {
		_ = ln.Close()
		return err
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }() // waited for below
	select {
	case err := <-served:
		return fmt.Errorf("faultproxy: %w", err)
	case <-ctx.Done():
	}
	// Requests still in their delay are abandoned.
	closeErr := srv.Close()
	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("faultproxy: %w", err)
	}
	return closeErr
}
