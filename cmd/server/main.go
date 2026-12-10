// Command server runs the RouteRewind HTTP service.
package main

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/api"
	"github.com/nirmalraj142007-byte/routerewind/internal/config"
	"github.com/nirmalraj142007-byte/routerewind/internal/segment"
	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
	"github.com/nirmalraj142007-byte/routerewind/web"
)

// Bounds of the shutdown steps after the HTTP drain.
const (
	loaderTimeout = 5 * time.Second
	flushTimeout  = time.Second
)

func main() {
	os.Exit(run())
}

func run() int {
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

	log.Info("config loaded", "addr", cfg.Addr, "env", cfg.Env, "store", cfg.Store,
		"segment", cfg.Segment, "collector", cfg.Collector, "peers_total", cfg.PeersTotal,
		"poll_interval", cfg.PollInterval.String(), "request_timeout", cfg.RequestTimeout.String(),
		"admin_enabled", cfg.AdminToken != "")

	holder := &serve.Holder{}
	// The loader is not cancelled by the signal itself but by its shutdown
	// step, which runs after the HTTP server has drained.
	loadCtx, cancelLoad := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelLoad()
	loaded := make(chan struct{})
	go func() {
		defer close(loaded)
		if cfg.Segment != "" {
			loadSegment(loadCtx, st, cfg.Segment, holder, log)
		}
	}()

	h := api.NewHandler(cfg, log, holder, static)
	serveErr := api.Run(ctx, api.NewHTTPServer(cfg, h), log,
		serve.Step{Name: "cancel loader", Timeout: loaderTimeout, Run: func(ctx context.Context) error {
			cancelLoad()
			select {
			case <-loaded:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}},
		serve.Step{Name: "flush logs", Timeout: flushTimeout, Run: func(context.Context) error {
			// slog writes straight to stdout; Sync only matters when stdout
			// is a file, and fails harmlessly on a pipe or terminal.
			_ = os.Stdout.Sync()
			return nil
		}},
	)
	// Also reached when the listener failed and no step ran.
	cancelLoad()
	<-loaded

	if serveErr != nil {
		log.Error("server", "err", serveErr)
		return 1
	}
	return 0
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

func loadSegment(ctx context.Context, st store.Store, name string, holder *serve.Holder, log *slog.Logger) {
	rc, attrs, err := st.ReaderAt(ctx, name)
	if err != nil {
		log.Error("segment open", "segment", name, "err", err)
		return
	}
	defer func() { _ = rc.Close() }()

	ix, stats, err := segment.Load(ctx, rc, attrs.Size)
	if err != nil {
		log.Error("segment load", "segment", name, "err", err)
		return
	}
	holder.Store(ix)
	log.Info("segment loaded",
		"segment", name,
		"generation", ix.Gen,
		"prefixes", len(ix.Prefixes),
		"events", len(ix.Ev),
		"bytes", stats.Bytes,
		"read_ms", stats.Read.Milliseconds(),
		"crc_ms", stats.CRC.Milliseconds(),
		"lpm_ms", stats.LPM.Milliseconds(),
		"forest_ms", stats.Forest.Milliseconds(),
		"validate_ms", stats.Validate.Milliseconds(),
	)
}
