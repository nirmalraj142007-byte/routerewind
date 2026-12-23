// Command server runs the RouteRewind HTTP service.
package main

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/api"
	"github.com/nirmalraj142007-byte/routerewind/internal/config"
	"github.com/nirmalraj142007-byte/routerewind/internal/manifest"
	"github.com/nirmalraj142007-byte/routerewind/internal/segment"
	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
	"github.com/nirmalraj142007-byte/routerewind/internal/version"
	"github.com/nirmalraj142007-byte/routerewind/web"
)

func main() {
	os.Exit(run())
}

func run() int {
	started := time.Now()
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	cfg, err := config.Load(os.Getenv)
	if err != nil {
		log.Error("config", "err", err)
		return 1
	}

	static, err := fs.Sub(web.Dist, "dist")
	if err != nil {
		log.Error("embedded web assets", "err", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, closer, err := openStore(ctx, cfg)
	if err != nil {
		log.Error("store", "err", err)
		return 1
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}

	sha, shaSource := version.Revision()
	log.Info("config loaded", "code_version", sha, "code_version_source", shaSource, "addr", cfg.Addr, "env", cfg.Env, "store", cfg.Store,
		"prefix", cfg.Prefix, "manifest", manifest.Name(cfg.Prefix), "collector", cfg.Collector, "peers_total", cfg.PeersTotal,
		"poll_interval", cfg.PollInterval.String(), "request_timeout", cfg.RequestTimeout.String(),
		"admin_enabled", cfg.AdminToken != "")

	holder := &serve.Holder{}
	poller := newPoller(cfg, st, holder, log, started)
	// The poller is not cancelled by the signal itself but by its shutdown
	// step, which runs after the HTTP server has drained: until then it may
	// finish a swap, and the requests in flight keep their generation.
	pollCtx, cancelPoll := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelPoll()
	polled := make(chan struct{})
	go func() {
		defer close(polled)
		if err := poller.Run(pollCtx); err != nil {
			log.Error("poller", "err", err)
		}
	}()

	conflicts := api.NewConflicts(st)
	opts := []api.Option{api.WithSwapper(poller), api.WithServerVersion(sha), api.WithConflicts(conflicts)}
	if inc, err := loadIncident(ctx, st, cfg.IncidentSegment); err != nil {
		// The incident dataset is optional: a local run may not have it.
		log.Warn("incident dataset not loaded", "segment", cfg.IncidentSegment, "err", err)
	} else {
		log.Info("incident dataset loaded", "segment", cfg.IncidentSegment, "generation", inc.Load().Gen)
		opts = append(opts, api.WithIncident(inc))
	}
	h := api.NewHandler(cfg, log, holder, static, opts...)
	// Run stops the background work too, whether it ends by a signal or by a
	// failed listener. It is not waited for again here: a goroutine that
	// ignored its cancel would keep the process past the shutdown budget.
	if err := api.Run(ctx, api.NewHTTPServer(cfg, h), log, shutdownSteps(cancelPoll, polled, conflicts)...); err != nil {
		log.Error("server", "err", err)
		return 1
	}
	return 0
}

// shutdownSteps is what follows the HTTP drain: the poller and the conflicts
// reads are cancelled together and waited for, then the logs are flushed.
func shutdownSteps(cancelPoll context.CancelFunc, polled <-chan struct{}, conflicts *api.Conflicts) []serve.Step {
	return []serve.Step{
		serve.LoaderStep(func() { cancelPoll(); conflicts.Stop() }, polled, conflicts.Stopped()),
		serve.FlushStep(os.Stdout.Sync),
	}
}

// loadIncident loads the incident segment once, into a Holder of its own that
// is never swapped.
func loadIncident(ctx context.Context, st store.Store, name string) (*serve.Holder, error) {
	rc, attrs, err := st.ReaderAt(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, err)
	}
	defer func() { _ = rc.Close() }()
	ix, _, err := segment.Load(ctx, rc, attrs.Size)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", name, err)
	}
	h := &serve.Holder{}
	h.Store(ix)
	return h, nil
}

func openStore(ctx context.Context, cfg config.Config) (store.Store, io.Closer, error) {
	switch cfg.Store {
	case config.StoreDir:
		d, err := store.NewDir(cfg.Dir)
		if err != nil {
			return nil, nil, err
		}
		return d, nil, nil
	case config.StoreGCS:
		g, err := store.NewGCS(ctx, cfg.Bucket)
		if err != nil {
			return nil, nil, err
		}
		return g, g, nil
	default:
		return nil, nil, config.ErrInvalid
	}
}

// newPoller is the server's poller: the manifest of the configured
// environment, every RR_POLL_INTERVAL.
func newPoller(cfg config.Config, st store.Store, holder *serve.Holder, log *slog.Logger, started time.Time) *serve.Poller {
	return &serve.Poller{
		St:       st,
		Manifest: manifest.Name(cfg.Prefix),
		Holder:   holder,
		Interval: cfg.PollInterval,
		Log:      log,
		Started:  started,
	}
}
