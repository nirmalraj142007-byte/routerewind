.PHONY: web build test up down check vuln fuzz-short fetch fetch-incident fetch-day2 fetch-verify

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

fetch-verify:
	go run ./cmd/fetch -mode verify -lock data/lock.json -root data/raw
