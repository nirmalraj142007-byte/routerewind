// Command fetch downloads RouteViews MRT archives (and the CAIDA prefix2as
// snapshot) into data/raw and records their SHA-256 in data/lock.json, or
// verifies every file in the lock.
//
//	go run ./cmd/fetch -window incident
//	go run ./cmd/fetch -from 2018-04-24T08:00:00Z -to 2018-04-24T10:00:00Z -window mine
//	go run ./cmd/fetch -mode verify -lock data/lock.json
//
// RouteViews data is licensed CC BY 4.0 (University of Oregon RouteViews).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/fetch"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(ctx, os.Args[1:], os.Stdout, log, time.Now()); err != nil {
		log.Error("fetch failed", "err", err)
		stop()
		os.Exit(1)
	}
}

type options struct {
	collector   string
	window      string
	from, to    string
	updates     bool
	ribs        bool
	caidaDay    string
	lock        string
	root        string
	parallel    int
	fileTimeout time.Duration
	mode        string
	listing     bool
}

func parseFlags(args []string) (options, error) {
	var o options
	fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
	fs.StringVar(&o.collector, "collector", fetch.DefaultCollector, "RouteViews collector")
	fs.StringVar(&o.window, "window", "", "window name; presets: incident (2018-04-24 08:00-16:00 UTC + CAIDA day), day2 (yesterday UTC), pinned (2026-11-07 to 2026-12-05 UTC)")
	fs.StringVar(&o.from, "from", "", "window start, RFC 3339 UTC (inclusive)")
	fs.StringVar(&o.to, "to", "", "window end, RFC 3339 UTC (exclusive for updates, inclusive for RIBs)")
	fs.BoolVar(&o.updates, "updates", true, "fetch 15-minute update files")
	fs.BoolVar(&o.ribs, "ribs", true, "fetch 2-hourly RIB dumps")
	fs.StringVar(&o.caidaDay, "caida-day", "", "also fetch CAIDA routeviews-rv2 prefix2as for this day (YYYY-MM-DD)")
	fs.StringVar(&o.lock, "lock", "data/lock.json", "lockfile path")
	fs.StringVar(&o.root, "root", "data/raw", "download root (CAIDA files go to <root>/caida/)")
	fs.IntVar(&o.parallel, "parallel", fetch.DefaultParallel, "concurrent downloads")
	fs.DurationVar(&o.fileTimeout, "file-timeout", 10*time.Minute, "time limit for one file, every attempt included (raise it when the archive is slow)")
	fs.StringVar(&o.mode, "mode", "record", "record | verify (verify checks every entry in the lock)")
	fs.BoolVar(&o.listing, "listing", false, "plan from the archive's directory listings (for months whose file names are stamped off the 15-minute and 2-hour marks, e.g. route-views2 before 2009)")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	return o, nil
}

// resolveWindow turns -window/-from/-to into a named range. Presets fill
// from, to and (for incident) the CAIDA day; they cannot be combined with
// -from/-to.
func resolveWindow(o *options, now time.Time) (string, fetch.Window, error) {
	preset := map[string]func() (string, string, string){
		"incident": func() (string, string, string) {
			return "2018-04-24T08:00:00Z", "2018-04-24T16:00:00Z", "2018-04-24"
		},
		"day2": func() (string, string, string) {
			to := now.UTC().Truncate(24 * time.Hour)
			return to.Add(-24 * time.Hour).Format(time.RFC3339), to.Format(time.RFC3339), ""
		},
		"pinned": func() (string, string, string) {
			return "2026-11-07T00:00:00Z", "2026-12-05T00:00:00Z", ""
		},
	}
	name := o.window
	if p, ok := preset[name]; ok {
		if o.from != "" || o.to != "" {
			return "", fetch.Window{}, fmt.Errorf("-window %s is a preset; do not combine it with -from/-to", name)
		}
		var day string
		o.from, o.to, day = p()
		if o.caidaDay == "" {
			o.caidaDay = day
		}
	}
	if o.from == "" || o.to == "" {
		return "", fetch.Window{}, errors.New("need -window incident|day2|pinned, or -from and -to")
	}
	if name == "" {
		name = "custom"
	}
	from, err := time.Parse(time.RFC3339, o.from)
	if err != nil {
		return "", fetch.Window{}, fmt.Errorf("-from: %w", err)
	}
	to, err := time.Parse(time.RFC3339, o.to)
	if err != nil {
		return "", fetch.Window{}, fmt.Errorf("-to: %w", err)
	}
	return name, fetch.Window{From: from.UTC(), To: to.UTC()}, nil
}

func run(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger, now time.Time) error {
	o, err := parseFlags(args)
	if err != nil {
		return err
	}
	mode, err := fetch.ParseMode(o.mode)
	if err != nil {
		return err
	}

	lock, err := fetch.ReadLock(o.lock)
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist) && mode == fetch.Record:
		lock = fetch.Lock{}
	default:
		return err
	}

	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = time.Minute
	tr.MaxConnsPerHost = max(o.parallel, 1)
	client := &http.Client{Transport: tr}

	if mode == fetch.Verify {
		return verify(ctx, client, lock, o, stdout, log)
	}

	name, win, err := resolveWindow(&o, now)
	if err != nil {
		return err
	}
	if lock.Collector != "" && lock.Collector != o.collector {
		return fmt.Errorf("lock %s is for collector %s, not %s", o.lock, lock.Collector, o.collector)
	}
	var entries []fetch.Entry
	if o.listing {
		list := func(ctx context.Context, url string) ([]string, error) { return fetch.ListDir(ctx, client, url) }
		entries, err = fetch.PlanListed(ctx, o.collector, win.From, win.To, o.updates, o.ribs, list)
	} else {
		entries, err = fetch.Plan(o.collector, win.From, win.To, o.updates, o.ribs)
	}
	if err != nil {
		return err
	}
	if o.caidaDay != "" {
		day, err := time.Parse(time.DateOnly, o.caidaDay)
		if err != nil {
			return fmt.Errorf("-caida-day: %w", err)
		}
		e, err := fetch.CAIDAEntry(ctx, client, fetch.CAIDABase, day)
		if err != nil {
			return err
		}
		entries = append(entries, e)
	}
	// Files already in the lock are checked against their recorded SHA-256.
	known := lock.Checksums()
	for i, e := range entries {
		if k, ok := known[e.Path]; ok && k.URL == e.URL {
			entries[i].SHA256 = k.SHA256
		}
	}

	log.Info("fetching", "window", name, "from", win.From, "to", win.To, "files", len(entries),
		"parallel", o.parallel, "root", o.root)
	got, stats, fetchErr := fetch.FetchWithTimeout(ctx, client, entries, o.root, o.parallel, mode, o.fileTimeout, log)

	// Record progress even after a partial failure; never drop old entries.
	var done []fetch.Entry
	for _, e := range got {
		if e.SHA256 != "" {
			done = append(done, e)
		}
	}
	lock.Collector = o.collector
	lock.Merge(done)
	if fetchErr == nil {
		if lock.Windows == nil {
			lock.Windows = map[string]fetch.Window{}
		}
		lock.Windows[name] = win
	}
	if err := fetch.WriteLock(o.lock, lock); err != nil {
		return errors.Join(fetchErr, err)
	}
	out := summary("record", stats) + fmt.Sprintf("lock        %s (%d entries)\n", o.lock, len(lock.Entries))
	if _, err := io.WriteString(stdout, out); err != nil {
		return errors.Join(fetchErr, fmt.Errorf("write summary: %w", err))
	}
	return fetchErr
}

func verify(ctx context.Context, client *http.Client, lock fetch.Lock, o options, stdout io.Writer, log *slog.Logger) error {
	if o.window != "" || o.from != "" || o.to != "" || o.caidaDay != "" {
		log.Warn("verify mode checks every entry in the lock; window flags are ignored")
	}
	_, stats, err := fetch.FetchWithTimeout(ctx, client, lock.Entries, o.root, o.parallel, fetch.Verify, o.fileTimeout, log)
	ok := stats.Skipped + stats.Downloaded
	out := summary("verify", stats) + fmt.Sprintf("verify %d/%d OK\n", ok, len(lock.Entries))
	if _, werr := io.WriteString(stdout, out); werr != nil {
		return errors.Join(err, fmt.Errorf("write summary: %w", werr))
	}
	return err
}

// summary renders the run summary; the caller writes it and checks the error.
func summary(mode string, s fetch.Stats) string {
	return fmt.Sprintf("mode        %s\n", mode) +
		fmt.Sprintf("planned     %d\n", s.Planned) +
		fmt.Sprintf("downloaded  %d (%s)\n", s.Downloaded, human(s.BytesDownloaded)) +
		fmt.Sprintf("skipped     %d (already present and checked)\n", s.Skipped) +
		fmt.Sprintf("missing     %d\n", s.Missing) +
		fmt.Sprintf("failed      %d\n", s.Failed) +
		fmt.Sprintf("bytes       %d (%s) present and checked\n", s.BytesTotal, human(s.BytesTotal))
}

func human(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
