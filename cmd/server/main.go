// Command server runs the RouteRewind HTTP service.
package main

import (
	"context"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/nirmalraj142007-byte/routerewind/internal/api"
	"github.com/nirmalraj142007-byte/routerewind/internal/config"
	"github.com/nirmalraj142007-byte/routerewind/web"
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

	log.Info("config loaded", "addr", cfg.Addr, "env", cfg.Env, "store", cfg.Store,
		"poll_interval", cfg.PollInterval.String(), "request_timeout", cfg.RequestTimeout.String(),
		"admin_enabled", cfg.AdminToken != "")

	h := api.NewHandler(cfg, log, api.NotReady{}, static)
	if err := api.Run(ctx, api.NewHTTPServer(cfg, h), log); err != nil {
		log.Error("server", "err", err)
		return 1
	}
	return 0
}
