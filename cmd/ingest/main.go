// Command ingest builds and publishes generations.
//
//	ingest full -from 2026-11-07T00:00:00Z -to 2026-12-05T00:00:00Z
//	ingest incremental -upto 2026-12-05T06:00:00Z
//
// The store comes from the environment as for the server: RR_STORE (dir or
// gcs), RR_DIR or RR_BUCKET, and RR_PREFIX, the environment the objects are
// named under. The Result is printed as JSON. A run that loses the manifest
// race publishes nothing and exits 0.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/config"
	"github.com/nirmalraj142007-byte/routerewind/internal/ingest"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Getenv, os.Stdout, log)
	stop()
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			log.Error("ingest", "err", err)
		}
		os.Exit(1)
	}
}

const usage = "usage: ingest full -from RFC3339 -to RFC3339 | ingest incremental -upto RFC3339 [-source dir|http] [-root data/raw] [-peers data/peers.json] [-window-days 28] [-downloaders 4] [-decoders GOMAXPROCS]"

type opts struct {
	mode            string
	from, to, upTo  time.Time
	root, peersPath string
	windowDays      int
	source          string
	pipe            ingest.PipelineConfig
}

func parse(args []string) (opts, error) {
	var o opts
	if len(args) == 0 {
		return o, errors.New(usage)
	}
	o.mode = args[0]
	fs := flag.NewFlagSet("ingest "+o.mode, flag.ContinueOnError)
	fs.StringVar(&o.root, "root", "data/raw", "raw data root")
	fs.StringVar(&o.peersPath, "peers", "data/peers.json", "peers JSON file")
	fs.IntVar(&o.windowDays, "window-days", 28, "retention window in days")
	fs.StringVar(&o.source, "source", "dir", "input: dir (files under -root) or http (stream the RouteViews archive)")
	fs.IntVar(&o.pipe.Downloaders, "downloaders", ingest.DefaultDownloaders, "files opened (downloaded) at once")
	fs.IntVar(&o.pipe.Decoders, "decoders", 0, "files decoded at once (0: GOMAXPROCS)")
	times := map[string]*time.Time{}
	switch o.mode {
	case "full":
		times["from"], times["to"] = &o.from, &o.to
	case "incremental":
		times["upto"] = &o.upTo
	default:
		return o, fmt.Errorf("unknown mode %q; %s", o.mode, usage)
	}
	raw := map[string]*string{}
	for name := range times {
		raw[name] = fs.String(name, "", "RFC 3339 time (required)")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments %v; %s", fs.Args(), usage)
	}
	for name, dst := range times {
		t, err := time.Parse(time.RFC3339, *raw[name])
		if err != nil {
			return o, fmt.Errorf("-%s: %w", name, err)
		}
		*dst = t.UTC()
	}
	if o.mode == "full" && !o.from.Before(o.to) {
		return o, fmt.Errorf("empty window: -from %s, -to %s", o.from.Format(time.RFC3339), o.to.Format(time.RFC3339))
	}
	if o.windowDays <= 0 {
		return o, fmt.Errorf("-window-days %d", o.windowDays)
	}
	if o.source != "dir" && o.source != "http" {
		return o, fmt.Errorf("-source %q: want dir or http", o.source)
	}
	return o, nil
}

func run(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer, log *slog.Logger) error {
	o, err := parse(args)
	if err != nil {
		return err
	}
	cfg, err := config.Load(getenv)
	if err != nil {
		return err
	}
	peers, err := loadPeers(o.peersPath)
	if err != nil {
		return err
	}
	st, closeStore, err := openStore(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeStore()

	icfg := ingest.Config{
		Env: cfg.Prefix, Collector: cfg.Collector, Peers: peers, WindowDays: o.windowDays,
		CodeVersion: codeVersion(log), Log: log, Pipeline: o.pipe,
	}
	var src ingest.Source = ingest.DirSource{Root: o.root, Collector: cfg.Collector}
	if o.source == "http" {
		src = &ingest.HTTPSource{Collector: cfg.Collector, Log: log}
	}
	log.Info("ingest", "mode", o.mode, "source", o.source, "env", cfg.Prefix, "store", cfg.Store, "peers", len(peers), "window_days", o.windowDays)
	var res ingest.Result
	if o.mode == "full" {
		res, err = ingest.Full(ctx, icfg, src, st, o.from, o.to)
	} else {
		res, err = ingest.Incremental(ctx, icfg, src, st, o.upTo)
	}
	if err != nil {
		return err
	}
	if res.LostRace {
		log.Info("lost manifest race, exiting cleanly", "gen", res.Gen)
	}
	b, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return fmt.Errorf("ingest: %w", err)
	}
	_, err = fmt.Fprintf(stdout, "%s\n", b)
	return err
}

func openStore(ctx context.Context, cfg config.Config) (store.Store, func(), error) {
	switch cfg.Store {
	case config.StoreGCS:
		g, err := store.NewGCS(ctx, cfg.Bucket)
		if err != nil {
			return nil, nil, fmt.Errorf("ingest: %w", err)
		}
		return g, func() { _ = g.Close() }, nil
	default:
		d, err := store.NewDir(cfg.Dir)
		if err != nil {
			return nil, nil, fmt.Errorf("ingest: %w", err)
		}
		return d, func() {}, nil
	}
}

func loadPeers(path string) ([]mrt.PeerKey, error) {
	b, err := os.ReadFile(path) //nolint:gosec // operator-supplied peers file
	if err != nil {
		return nil, fmt.Errorf("ingest: peers: %w", err)
	}
	var pj []struct {
		Addr string `json:"addr"`
		ASN  uint32 `json:"asn"`
	}
	if err := json.Unmarshal(b, &pj); err != nil {
		return nil, fmt.Errorf("ingest: peers: %w", err)
	}
	peers := make([]mrt.PeerKey, 0, len(pj))
	for _, p := range pj {
		a, err := netip.ParseAddr(p.Addr)
		if err != nil {
			return nil, fmt.Errorf("ingest: peer %q: %w", p.Addr, err)
		}
		peers = append(peers, mrt.PeerKey{Addr: a, ASN: p.ASN})
	}
	return peers, nil
}

// codeVersion is the git SHA the binary was built from, "" when unknown or
// built from a modified tree.
func codeVersion(log *slog.Logger) string {
	var rev, modified string
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				modified = s.Value
			}
		}
	}
	if len(rev) != 40 || modified != "false" {
		log.Warn("code version not recorded", "revision", rev, "modified", modified)
		return ""
	}
	return rev
}
