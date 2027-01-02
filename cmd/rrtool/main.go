// Command rrtool is the RouteRewind developer CLI.
//
//	rrtool day2   -root data/raw -collector route-views2 -day 2026-11-28 -out results
//	rrtool cut    -in data/raw/route-views2/2018.04/UPDATES/updates.20180424.1100.bz2 -out x.mrt -records 300
//	rrtool reduce -root data/raw -collector route-views2 -day 2026-11-28 -peers data/peers.json
//	rrtool oracle -root data/raw -collector route-views2 -day 2026-11-28 -peers data/peers.json -n 100000 -seed 1 -workers 8
//	rrtool oracle -size 28d -n 100000           (release run over the pinned window)
//	rrtool oracle -size 1d -days 4 -n 2500000   (release runs over four pinned days)
//	rrtool replay -window pinned
//	rrtool benchprep -sizes 1,3,7 -from 2026-11-28 -out $RR_BENCH_DIR
//	rrtool latency -size 7d -n 1000000
//	rrtool gcstudy -size 28d -struct rr,b0p -dur 60s
//	rrtool fulltable -size 28d
//	rrtool racestress -dur 5m -readers 64 -swap 10ms -size 1d   (go run -race)
//	rrtool machine -out results/raw/machine.txt
//	rrtool bench-ingest -day 2026-11-07 -workers 1,2,4,8 -reps 3 -out results/raw/concurrency/<date>-speedup-local.txt
//	rrtool build  -root data/raw -collector route-views2 -from 2026-11-28T00:00:00Z -to 2026-11-29T00:00:00Z -peers data/peers.json -out data/store/segments/local/sample.rrwd
//	rrtool oracle -day 2026-11-07 -segment-dir data/store -prefix prod
//	rrtool ribcheck -rib data/raw/route-views2/2026.12/RIBS/rib.20261204.2200.bz2 -segment-dir data/store -prefix prod
//	rrtool verify -from-dir data/store -prefix prod -n 100000 -seed 1 -workers 8
//	rrtool publish -from-dir data/store -prefix prod [-bucket NAME | -to-dir DIR] [-dry-run]
//	rrtool corrupt-publish -prefix prod (-bucket NAME | -to-dir DIR) [-from-dir DIR] [-dry-run]   (failure test F4)
//	rrtool faultproxy -listen 127.0.0.1:9099 -upstream https://archive.routeviews.org -latency 10s -fail 0.5   (F5)
//	rrtool abuse -url https://service   (F6; RR_ADMIN_TOKEN in the environment)
//	rrtool loadreport [-dir results/raw/k6] [-out results/load.md]
//	rrtool coldreport [-dir results/raw/coldstart] [-out results/coldstart.md]
//	rrtool profilereport -in results/raw/pprof/<date>-profile-cloud.json [-out results/profile.md]
//	rrtool detect -dataset incident -root data/raw -from 2018-04-24T08:00:00Z -to 2018-04-24T16:00:00Z -peers data/peers-2018.json -out results
//
// RouteViews data is licensed CC BY 4.0 (University of Oregon RouteViews).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(ctx, os.Args[1:], os.Stdout, log); err != nil {
		log.Error("rrtool failed", "err", err)
		stop()
		os.Exit(1)
	}
}

var errUsage = errors.New("usage: rrtool <day2|cut|reduce|replay|oracle|build|benchprep|bench-ingest|racestress|latency|gcstudy|fulltable|machine|verify|ribcheck|publish|corrupt-publish|faultproxy|abuse|detect|rank2|incident|staleness|triage|conflicts-rev|loadreport|coldreport|profilereport> [flags]")

func run(ctx context.Context, args []string, stdout io.Writer, log *slog.Logger) error {
	if len(args) == 0 {
		return errUsage
	}
	switch args[0] {
	case "day2":
		return runDay2(ctx, args[1:], stdout, log)
	case "cut":
		return runCut(ctx, args[1:], stdout)
	case "reduce":
		return runReduce(ctx, args[1:], stdout, log)
	case "replay":
		return runReplay(ctx, args[1:], stdout, log)
	case "oracle":
		return runOracle(ctx, args[1:], stdout, log)
	case "oracle-bench":
		return runOracleBench(ctx, args[1:], stdout, log)
	case "build":
		return runBuild(ctx, args[1:], stdout, log)
	case "benchprep":
		return runBenchprep(ctx, args[1:], stdout, log)
	case "bench-ingest":
		return runBenchIngest(ctx, args[1:], stdout, log)
	case "racestress":
		return runRaceStress(ctx, args[1:], stdout, log)
	case "latency":
		return runLatency(ctx, args[1:], stdout, log)
	case "gcstudy":
		return runGCStudy(ctx, args[1:], stdout, log)
	case "fulltable":
		return runFullTable(ctx, args[1:], stdout, log)
	case "machine":
		return runMachine(args[1:], stdout)
	case "ribcheck":
		return runRIBCheck(ctx, args[1:], stdout, log)
	case "verify":
		return runVerify(ctx, args[1:], stdout, log)
	case "publish":
		return runPublish(ctx, args[1:], stdout, log)
	case "corrupt-publish":
		return runCorruptPublish(ctx, args[1:], stdout, log)
	case "faultproxy":
		return runFaultProxy(ctx, args[1:], stdout, log)
	case "abuse":
		return runAbuse(ctx, args[1:], stdout)
	case "detect":
		return runDetect(ctx, args[1:], stdout, log)
	case "incident":
		return runIncident(ctx, args[1:], stdout, log)
	case "staleness":
		return runStaleness(ctx, args[1:], stdout, log)
	case "conflicts-rev":
		return runConflictsRev(ctx, args[1:], stdout, log)
	case "triage":
		return runTriage(ctx, args[1:], stdout, log)
	case "loadreport":
		return runLoadReport(ctx, args[1:], stdout)
	case "coldreport":
		return runColdReport(ctx, args[1:], stdout)
	case "profilereport":
		return runProfileReport(ctx, args[1:], stdout)
	case "rank2":
		return runRank2(ctx, args[1:], stdout, log)
	default:
		return fmt.Errorf("unknown subcommand %q: %w", args[0], errUsage)
	}
}
