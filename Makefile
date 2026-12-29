.PHONY: final-run evidence-check freeze-check fail-F1 fail-F2 fail-F3 fail-F4 fail-F5 fail-F6 fail-F7 fail-all fuzz-long replay oracle long-run bench-ingest web build test test-real race-count up down check vuln fuzz-short bench latency-pinned fetch fetch-incident fetch-day2 fetch-pinned fetch-verify sample gcp-bootstrap deploy upload-sample smoke killswitch stop-check

web:
	cd web && npm ci && npm run build

build: web
	go build ./...

test:
	go test -race ./...

# Incremental equals full on the pinned days 1-2 of data/raw (R10): decodes
# four days of updates, about 25 minutes locally. No -race: the race detector
# adds hours and memory and finds nothing go test -race ./... does not.
test-real:
	RR_REAL_DATA=1 go test -count=1 -timeout 2h -run 'TestIncrementalEqualsFull_Real' -v ./internal/ingest

# The concurrent packages 20 times under the race detector: a test that depends
# on scheduling fails here. The timeout is per package; go test's default of 10
# minutes is for one pass, not 20.
race-count:
	go test -race -count=20 -timeout 40m ./internal/serve ./internal/ingest ./internal/api

up:
	mkdir -p data/store
	docker compose up -d --build

down:
	docker compose down

check:
	@test -z "$$(gofmt -l .)" || { echo "gofmt needed:"; gofmt -l .; exit 1; }
	go vet ./...

vuln:
	scripts/govulncheck.sh

fuzz-short:
	scripts/fuzz-short.sh

# R51: every fuzz target for FUZZTIME (default 1h) each; hours in total.
fuzz-long:
	scripts/fuzz-long.sh

# R38: replay the pinned window against every 2-hourly dump (results/replay.md).
replay:
	go run ./cmd/rrtool replay -window pinned

# R37: the release oracle run (results/oracle.txt).
oracle:
	scripts/release-oracle.sh

# R37 and R51 unattended: oracle, then fuzzing, resumable (scripts/long-run.sh).
long-run:
	scripts/long-run.sh

# RouteViews downloads (CC BY 4.0). Files land in data/raw (gitignored);
# URL, SHA-256 and size of each are recorded in data/lock.json (committed).
WINDOW ?= incident

fetch:
	go run ./cmd/fetch -window $(WINDOW) -lock data/lock.json -root data/raw

fetch-incident:
	go run ./cmd/fetch -window incident -lock data/lock.json -root data/raw

fetch-day2:
	go run ./cmd/fetch -window day2 -lock data/lock.json -root data/raw

fetch-pinned:
	go run ./cmd/fetch -window pinned -lock data/lock.json -root data/raw

fetch-verify:
	go run ./cmd/fetch -mode verify -lock data/lock.json -root data/raw

# One-day segment of real data (the Day-2 day, `make fetch-day2` first).
sample:
	go run -buildvcs=true ./cmd/rrtool build -root data/raw -collector route-views2 \
		-from 2026-11-28T00:00:00Z -to 2026-11-29T00:00:00Z -peers data/peers.json \
		-out data/store/segments/local/sample.rrwd

gcp-bootstrap:
	scripts/gcp-bootstrap.sh

upload-sample:
	scripts/upload-sample.sh

deploy:
	scripts/deploy.sh

smoke:
	@test -n "$(URL)" || { echo "Usage: SMOKE_T=<RFC3339> make smoke URL=<service url>"; exit 2; }
	scripts/smoke.sh "$(URL)"

# Failure tests (blueprint §10, R56-R62); logs in results/raw/fail. F3 and F5
# run locally; F1, F2, F4, F6 and F7 on the live service, job and bucket
# (.env.gcp). F4 publishes a corrupt generation and restores it; F7 needs
# scripts/deploy-k6.sh first.
fail-F1:
	scripts/fail/F1.sh

fail-F2:
	scripts/fail/F2.sh

fail-F3:
	scripts/fail/F3.sh

fail-F4:
	scripts/fail/F4.sh

fail-F5:
	scripts/fail/F5.sh

fail-F6:
	scripts/fail/F6.sh

fail-F7:
	scripts/fail/F7.sh

# One after another, whatever -j says; the first that fails or is inconclusive
# stops the series.
fail-all:
	$(MAKE) fail-F1
	$(MAKE) fail-F2
	$(MAKE) fail-F3
	$(MAKE) fail-F4
	$(MAKE) fail-F5
	$(MAKE) fail-F6
	$(MAKE) fail-F7

killswitch:
	scripts/killswitch.sh

stop-check:
	scripts/stop-check.sh

# Benchmarks (R46, blueprint §10). Inputs (Change streams, set tables, B3
# snapshots and the saved query files, seed 42, 1M queries) live in
# RR_BENCH_DIR (gitignored); benchprep writes a size once and keeps it.
# BENCH_FROM is the first day of every size: the pinned window's first day
# (data/lock.json). The 2026-12-05/06 results used the 2026-11-28 sample,
# taken before the pinned window was fetched. The 14-day input was cut from the
# 28-day one (`rrtool benchprep -derive-from data/bench:28 -sizes 14`), which
# gives the 1/3/7-day files byte for byte. No -race and no debug flags here; -v only
# so that skipped sizes and structures print their reason in the raw file.
SIZES ?= 1,3,7
COUNT ?= 10
# A soft heap limit, the same for every structure, so that a 28-day build cannot
# push a 7.6 GB laptop into swap; the B2 and B2b guards take 60% of it.
BENCH_MEMLIMIT ?= 5GiB
LABEL ?= first
BENCH ?= .
BENCH_FROM ?= 2026-11-07
RR_BENCH_DIR ?= data/bench
BENCH_DATE := $(shell date -u +%Y-%m-%d)
SIZE ?= 1d
RUNS ?= 5
CPUS ?= 0-11
PROCS ?= 12
BENCH_RAW = results/raw/bench/$(BENCH_DATE)-$(LABEL)-local.txt
BENCH_STAT = results/raw/bench/$(BENCH_DATE)-$(LABEL)-benchstat.txt
# Records that every run rewrites. The final run gives its own names, so that no
# earlier raw file changes (scripts/final-run.sh).
BENCH_MACHINE ?= results/raw/machine.txt
BENCH_SUMS ?= results/raw/bench/queries-sha256.txt

bench:
	mkdir -p results/raw/bench $(RR_BENCH_DIR)
	go run ./cmd/rrtool benchprep -sizes $(SIZES) -from $(BENCH_FROM) -out $(RR_BENCH_DIR)
	go run ./cmd/rrtool machine -out $(BENCH_MACHINE) > $(BENCH_RAW)
	GOMEMLIMIT=$(BENCH_MEMLIMIT) RR_BENCH_DIR=$(abspath $(RR_BENCH_DIR)) RR_BENCH_SIZES=$(SIZES) go test -v -run='^$$' -bench='$(BENCH)' -benchmem -count=$(COUNT) -timeout 0 ./bench >> $(BENCH_RAW)
	go run ./cmd/rrtool machine | sed "s/^/# GOMEMLIMIT=$(BENCH_MEMLIMIT); machine at the end: /" >> $(BENCH_RAW)
	scripts/benchstat.sh $(BENCH_RAW) $(SIZES) > $(BENCH_STAT)
	scripts/query-sums.sh $(RR_BENCH_DIR) $(BENCH_FROM) > $(BENCH_SUMS)

# The final controlled run (blueprint §10, Day 24), unattended and resumable.
final-run:
	scripts/final-run.sh

# Is there raw evidence for each of V1-V34? And has results/raw changed since
# the evidence-freeze tag (also a CI step)?
evidence-check:
	scripts/evidence-check.sh

freeze-check:
	scripts/freeze-check.sh

# DDR-2 latency series: a warm-up run, then RUNS pinned runs and their median p99.
latency-pinned:
	RR_BENCH_DIR=$(abspath $(RR_BENCH_DIR)) SIZE=$(SIZE) RUNS=$(RUNS) CPUS=$(CPUS) PROCS=$(PROCS) scripts/latency-pinned.sh

# Decode speed-up of the ingest pipeline (V25, R18, R53): the pinned window's
# first day of update files (96), decoded REPS times with each decoder count.
# Writes the machine record first (power state included: run on mains).
WORKERS ?= 1,2,4,8
INGEST_REPS ?= 3
INGEST_DAY ?= $(BENCH_FROM)

bench-ingest:
	mkdir -p results/raw/concurrency
	go run ./cmd/rrtool machine -out results/raw/machine.txt
	go build -o $(RR_BENCH_DIR)/rrtool ./cmd/rrtool
	$(RR_BENCH_DIR)/rrtool bench-ingest -day $(INGEST_DAY) -workers $(WORKERS) -reps $(INGEST_REPS) \
		-out results/raw/concurrency/$(BENCH_DATE)-speedup-local.txt
