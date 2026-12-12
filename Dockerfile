# syntax=docker/dockerfile:1

# ---- Stage 1: build the web console ----
FROM node:22.23.5 AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

# ---- Stage 2: build the Go binaries ----
FROM golang:1.27.5 AS build
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
COPY --from=web /src/web/dist ./web/dist
# CODE_VERSION is the full git SHA (40 hex digits) the image is built from:
# .git is not in the build context, so it is linked in and recorded in every
# manifest and segment header and in /v1/meta. Empty means unknown.
ARG CODE_VERSION=""
RUN LDFLAGS="-s -w -X github.com/nirmalraj142007-byte/routerewind/internal/version.revision=${CODE_VERSION}" && \
    CGO_ENABLED=0 go build -trimpath -ldflags="$LDFLAGS" -o /out/server ./cmd/server && \
    CGO_ENABLED=0 go build -trimpath -ldflags="$LDFLAGS" -o /out/ingest ./cmd/ingest

# ---- Stage 3: minimal runtime ----
# One image, two programs: the service runs /server (the entrypoint); the
# Cloud Run job rr-ingest runs /ingest (--command /ingest), which reads the
# listed peers from /etc/routerewind/peers.json.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/server /server
COPY --from=build /out/ingest /ingest
COPY data/peers.json /etc/routerewind/peers.json
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/server"]
