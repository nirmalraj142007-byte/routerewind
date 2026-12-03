.PHONY: web build test up down check vuln fuzz-short fetch fetch-incident fetch-day2 fetch-pinned fetch-verify sample gcp-bootstrap deploy upload-sample smoke killswitch stop-check

web:
	cd web && npm ci && npm run build

build: web
	go build ./...

test:
	go test -race ./...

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

killswitch:
	scripts/killswitch.sh

stop-check:
	scripts/stop-check.sh
