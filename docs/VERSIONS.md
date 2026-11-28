# Pinned versions

Every version the project builds, tests or ships with. Nothing uses `:latest`
or a floating range in CI or images. Pinned on 2026-11-28 (Phase 0B).

| Name | Version | Date pinned | Why |
| --- | --- | --- | --- |
| Go toolchain | 1.27.4 (`go 1.27` in go.mod) | 2026-11-28 | Language and standard library; `go tool` directive, `testing/synctest`, iterators |
| github.com/gaissmai/bart | v0.30.0 | 2026-11-28 | Longest-prefix-match trie with persistent (copy-on-write) inserts for the prefix forest |
| github.com/osrg/gobgp/v3 | v3.37.0 | 2026-11-28 | MRT (RFC 6396) and BGP message decoding of RouteViews files; must be >= v3.35.0 (CVE-2025-43970) |
| golang.org/x/sync | v0.25.0 | 2026-11-28 | `errgroup` for bounded, cancellable ingest fan-out |
| pgregory.net/rapid | v1.3.0 | 2026-11-28 | Property-based tests (`TestProp_Xxx`) |
| cloud.google.com/go/storage | v1.71.1 | 2026-11-28 | GCS evidence and segment storage; generation-match preconditions for manifest commits |
| golang.org/x/perf/cmd/benchstat | v0.0.0-20261117185222-4febdb082b2c | 2026-11-28 | Statistical comparison of benchmark runs (`go tool benchstat`) |
| golang.org/x/vuln/cmd/govulncheck | v1.10.0 | 2026-11-28 | Reachability-aware vulnerability scan in CI (`go tool govulncheck`) |
| golangci-lint | v2.15.0 (via golangci/golangci-lint-action v9.3.0) | 2026-11-28 | Lint aggregator (staticcheck, errcheck, gosec, ...); config in `.golangci.yml` |
| gitleaks | via gitleaks/gitleaks-action v3.0.0 | 2026-11-28 | Secret scan of every push and PR |
| Node.js | 22.23.5 (`web/.nvmrc`, CI `node-version: 22`) | 2026-11-28 | Builds the embedded web console |
| react | 19.3.1 | 2026-11-28 | Web console UI (from web/package-lock.json) |
| react-dom | 19.3.1 | 2026-11-28 | Web console UI (from web/package-lock.json) |
| vite | 8.4.0 | 2026-11-28 | Web console bundler (from web/package-lock.json) |
| typescript | 7.0.2 | 2026-11-28 | Web console type checking (from web/package-lock.json) |
| Image `node` | `node:22.23.5` | 2026-11-28 | Dockerfile web build stage |
| Image `golang` | `golang:1.27.4` | 2026-11-28 | Dockerfile Go build stage |
| Image distroless | `gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab` | 2026-11-28 | Runtime image: static, no shell, non-root. `nonroot` is a moving tag, so it is pinned by digest |
| Image fake-gcs-server | `fsouza/fake-gcs-server:1.56.1` | 2026-11-28 | Local and CI GCS emulator (compose `fake-gcs`, CI `integration` job) |
| Image k6 | `grafana/k6:2.4.0` | 2026-11-28 | Load tests (used later, R54) |
| actions/checkout | v7.0.1 (`@v7`) | 2026-11-28 | CI |
| actions/setup-go | v7.1.0 (`@v7`) | 2026-11-28 | CI, reads the Go version from go.mod |
| actions/setup-node | v7.1.0 (`@v7`) | 2026-11-28 | CI, Node 22 with npm cache |

## GoBGP v4 check

`go list -m -versions github.com/osrg/gobgp/v4` on 2026-11-28 lists stable
releases v4.0.0 through v4.11.0, so a stable v4 does exist. We stay on v3
(v3.37.0, the latest v3, above the v3.35.0 CVE-2025-43970 floor) as the stack
requires. Revisit only if v3 stops receiving security fixes.

## API notes

### bart v0.30.0 (`bart.Table[V]`)

| Need | Exact name |
| --- | --- |
| Insert | `func (t *Table[V]) Insert(pfx netip.Prefix, val V)` |
| Longest-prefix lookup by address | `func (t *Table[V]) Lookup(ip netip.Addr) (val V, ok bool)` |
| Longest-prefix lookup by prefix | `func (t *Table[V]) LookupPrefix(pfx netip.Prefix) (val V, ok bool)` and `LookupPrefixLPM(pfx) (lpmPfx netip.Prefix, val V, ok bool)` |
| Persistent insert | `func (t *Table[V]) InsertPersist(pfx netip.Prefix, val V) *Table[V]` (receiver unchanged; touched nodes cloned, the rest shared). Also `DeletePersist`, `ModifyPersist`, `UnionPersist` |
| Supernets iteration | `func (t *Table[V]) Supernets(pfx netip.Prefix) iter.Seq2[netip.Prefix, V]` (order: longest match first, towards least specific) |

Other variants exist: `bart.Fast[V]` and `bart.Lite` (no payload). Exact-match
is `Get`; `Contains(ip)` is membership only.

### GoBGP v3.37.0 `pkg/packet/mrt`

| Need | Exact name |
| --- | --- |
| Header parse | No free function: `(*MRTHeader).DecodeFromBytes(data []byte) error` on a zero `MRTHeader` (header length constant `MRT_COMMON_HEADER_LEN` = 12 bytes); `(*MRTHeader).GetTime()` |
| Body parse | `func ParseMRTBody(h *MRTHeader, data []byte) (*MRTMessage, error)`; result `MRTMessage{Header, Body}` where `Body` is the `Body` interface |
| Split (for `bufio.Scanner`) | `func SplitMrt(data []byte, atEOF bool) (advance int, token []byte, err error)` |
| BGP4MP messages | `*BGP4MPMessage` (wraps `BGP4MPHeader` and `BGPMessage *bgp.BGPMessage`); MRT type `BGP4MP` (16) / `BGP4MP_ET` (17), subtypes `MESSAGE`, `MESSAGE_AS4`, `MESSAGE_LOCAL`, `MESSAGE_AS4_LOCAL`, and the `*_ADDPATH` variants |
| BGP4MP state changes | `*BGP4MPStateChange` (`OldState`, `NewState BGPState`); subtypes `STATE_CHANGE`, `STATE_CHANGE_AS4` |
| PEER_INDEX_TABLE | `*PeerIndexTable` (`CollectorBgpId`, `ViewName`, `Peers []*Peer`); MRT type `TABLE_DUMPv2` (13), subtype `PEER_INDEX_TABLE` |
| RIB entries | `*Rib` (`SequenceNumber`, `Prefix bgp.AddrPrefixInterface`, `Entries []*RibEntry`, `RouteFamily`), each `*RibEntry` (`PeerIndex`, `OriginatedTime`, `PathIdentifier`, `PathAttributes`); subtypes `RIB_IPV4_UNICAST`, `RIB_IPV6_UNICAST`, `RIB_IPV4_UNICAST_ADDPATH`, `RIB_IPV6_UNICAST_ADDPATH` (also multicast/generic) |
