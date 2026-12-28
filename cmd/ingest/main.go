// Command ingest builds and publishes generations.
//
//	ingest full -from 2026-11-07T00:00:00Z -to 2026-12-05T00:00:00Z
//	ingest incremental -upto 2026-12-05T06:00:00Z
//	RR_JOB=1 ingest incremental            (the Cloud Run job rr-ingest)
//
// The store comes from the environment as for the server: RR_STORE (dir or
// gcs), RR_DIR or RR_BUCKET, and RR_PREFIX, the environment the objects are
// named under. The Result is printed as JSON.
//
// full builds the next generation from scratch over [-from, -to): generation 1
// on an empty store, or the one after the current manifest's, committed at
// that manifest's object generation, so a backfill replaces the lineage.
//
// With RR_JOB=1 only incremental runs: it streams the RouteViews archive
// (-source http) towards the end of the newest complete 15-minute update file
// the archive lists (or -upto), in windows of at most -max-span (default 6h),
// each committed as its own generation, for as many windows as fit in
// -budget (default 22m, inside the job's 30-minute timeout): a job that has
// fallen behind catches up over its runs. It reads the peers from
// /etc/routerewind/peers.json.
//
// -archive-base replaces the archive root for -source http: failure test F5
// points it at a fault-injecting proxy (rrtool faultproxy).
//
// Exit status 0: published; or lost the manifest race (another run
// published); or nothing new (the window already ends there: a retried or
// duplicate trigger). 1: failed; the window that failed published nothing
// (windows of the same run before it stay published).
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/config"
	"github.com/nirmalraj142007-byte/routerewind/internal/fetch"
	"github.com/nirmalraj142007-byte/routerewind/internal/ingest"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
	"github.com/nirmalraj142007-byte/routerewind/internal/version"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], sys{getenv: os.Getenv, stdout: os.Stdout, log: log, now: time.Now})
	stop()
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			log.Error("ingest", "err", err)
		}
		os.Exit(1)
	}
}

const usage = "usage: ingest full -from RFC3339 -to RFC3339 | ingest incremental -upto RFC3339 [-source dir|http] [-root data/raw] [-peers data/peers.json] [-window-days 28] [-max-span 0] [-archive-base URL] [-downloaders 4] [-decoders GOMAXPROCS]; with RR_JOB=1: ingest incremental [-upto RFC3339]"

// Job-mode defaults (RR_JOB=1): the image's peers file, the catch-up window
// (one Scheduler period) and the time budget for windows, which leaves the
// longest window seen (about 4 min for 6 h on the job's 2 vCPU) and margin
// inside the job's 30-minute task timeout.
const (
	jobPeers   = "/etc/routerewind/peers.json"
	jobMaxSpan = 6 * time.Hour
	jobBudget  = 22 * time.Minute
)

// sys is what run takes from the process.
type sys struct {
	getenv  func(string) string
	stdout  io.Writer
	log     *slog.Logger
	now     func() time.Time
	archive string // RouteViews archive root; "" is the real one
}

type opts struct {
	mode            string
	job             bool
	from, to, upTo  time.Time
	root, peersPath string
	windowDays      int
	maxSpan, budget time.Duration
	source          string
	archiveBase     string // -archive-base; "" is sys.archive
	pipe            ingest.PipelineConfig
}

func parse(args []string, job bool) (opts, error) {
	o := opts{job: job}
	if len(args) == 0 {
		return o, errors.New(usage)
	}
	o.mode = args[0]
	if job && o.mode != "incremental" {
		return o, fmt.Errorf("RR_JOB=1 runs only incremental, not %q", o.mode)
	}
	peersDefault, sourceDefault, spanDefault, budgetDefault := "data/peers.json", "dir", time.Duration(0), time.Duration(0)
	if job {
		peersDefault, sourceDefault, spanDefault, budgetDefault = jobPeers, "http", jobMaxSpan, jobBudget
	}
	fs := flag.NewFlagSet("ingest "+o.mode, flag.ContinueOnError)
	fs.StringVar(&o.root, "root", "data/raw", "raw data root")
	fs.StringVar(&o.peersPath, "peers", peersDefault, "peers JSON file")
	fs.IntVar(&o.windowDays, "window-days", 28, "retention window in days")
	fs.DurationVar(&o.maxSpan, "max-span", spanDefault, "incremental: advance the window at most this far per generation (0: no bound)")
	fs.DurationVar(&o.budget, "budget", budgetDefault, "incremental: publish windows of -max-span until this much time is spent (0: one window)")
	fs.StringVar(&o.source, "source", sourceDefault, "input: dir (files under -root) or http (stream the RouteViews archive)")
	fs.StringVar(&o.archiveBase, "archive-base", "", "with -source http: archive root instead of "+fetch.ArchiveBase)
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
		raw[name] = fs.String(name, "", "RFC 3339 time (required; in job mode -upto defaults to the newest complete file)")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments %v; %s", fs.Args(), usage)
	}
	for name, dst := range times {
		if job && *raw[name] == "" {
			continue // found from the archive listing
		}
		t, err := time.Parse(time.RFC3339, *raw[name])
		if err != nil {
			return o, fmt.Errorf("-%s: %w", name, err)
		}
		*dst = t.UTC()
	}
	if o.maxSpan < 0 || o.budget < 0 {
		return o, fmt.Errorf("-max-span %v, -budget %v", o.maxSpan, o.budget)
	}
	if job && o.source != "http" {
		return o, fmt.Errorf("RR_JOB=1 streams the archive: -source %q", o.source)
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
	if o.archiveBase != "" {
		u, err := url.Parse(o.archiveBase)
		if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
			return o, fmt.Errorf("-archive-base %q: want an http or https URL", o.archiveBase)
		}
		if o.source != "http" {
			return o, fmt.Errorf("-archive-base needs -source http, not %q", o.source)
		}
		o.archiveBase = strings.TrimRight(o.archiveBase, "/")
	}
	return o, nil
}

func run(ctx context.Context, args []string, sy sys) error {
	log := sy.log
	o, err := parse(args, sy.getenv("RR_JOB") == "1")
	if err != nil {
		return err
	}
	cfg, err := config.Load(sy.getenv)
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
		CodeVersion: codeVersion(log), Log: log, Pipeline: o.pipe, MaxSpan: o.maxSpan,
		FailAt: sy.getenv("RR_FAIL_AT"),
	}
	var src ingest.Source = ingest.DirSource{Root: o.root, Collector: cfg.Collector}
	if o.source == "http" {
		hs := &ingest.HTTPSource{Collector: cfg.Collector, Base: cmp.Or(o.archiveBase, sy.archive), Log: log}
		src = hs
		if o.mode == "incremental" && o.upTo.IsZero() {
			if o.upTo, err = hs.Latest(ctx, sy.now(), ingest.DefaultUpdateEvery); err != nil {
				return err
			}
		}
	}
	log.Info("ingest", "mode", o.mode, "job", o.job, "source", o.source, "env", cfg.Prefix, "store", cfg.Store,
		"peers", len(peers), "window_days", o.windowDays, "upto", o.upTo, "max_span", o.maxSpan.String(),
		"decoders", o.pipe.Decoders)
	var results []ingest.Result
	switch {
	case o.mode == "full":
		var res ingest.Result
		if res, err = ingest.Full(ctx, icfg, src, st, o.from, o.to); err == nil {
			results = []ingest.Result{res}
		}
	case o.budget > 0:
		results, err = ingest.CatchUp(ctx, icfg, src, st, o.upTo, o.budget, sy.now)
	default:
		var res ingest.Result
		if res, err = ingest.Incremental(ctx, icfg, src, st, o.upTo); err == nil {
			results = []ingest.Result{res}
		}
	}
	for _, res := range results {
		if res.LostRace {
			continue // logged once, where the commit failed
		}
		log.Info("published", "gen", res.Gen, "up_to", res.UpTo, "files", res.Files,
			"changes_indexed", res.ChangesIndexed, "bytes_written", res.BytesWritten,
			"decode_errors", res.DecodeErrors, "duration_s", res.Duration.Seconds(), "deleted", len(res.Deleted))
	}
	if errors.Is(err, ingest.ErrUpToDate) {
		// A retried or duplicate trigger whose work is already published.
		log.Info("nothing new, exiting cleanly", "err", err)
		return nil
	}
	if out := printResults(sy.stdout, results); err == nil {
		err = out
	}
	return err
}

// printResults writes the published windows' Results as JSON: one object for
// a single run, an array for a catch-up.
func printResults(w io.Writer, results []ingest.Result) error {
	if len(results) == 0 {
		return nil
	}
	var v any = results
	if len(results) == 1 {
		v = results[0]
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("ingest: %w", err)
	}
	_, err = fmt.Fprintf(w, "%s\n", b)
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

// codeVersion is the git SHA the binary was built from (internal/version:
// the linker's value in the image, else Go's stamp of a clean tree), ""
// when unknown or built from a modified tree.
func codeVersion(log *slog.Logger) string {
	sha, source := version.Revision()
	if sha == "" {
		log.Warn("code version not recorded: build with -ldflags -X .../internal/version.revision=<sha>, or from a clean tree")
		return ""
	}
	log.Info("code version", "code_version", sha, "source", source)
	return sha
}
