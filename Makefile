.PHONY: web build test up down check fuzz-short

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

fuzz-short:
	scripts/fuzz-short.sh
