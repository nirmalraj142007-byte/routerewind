# Pinned versions

Every version the project builds, tests or ships with. Nothing uses `:latest`
or a floating range in CI or images. Pinned on 2026-11-28 (Phase 0B).

| Name | Version | Date pinned | Why |
| --- | --- | --- | --- |
| Go toolchain | 1.27.5 (`go 1.27`, `toolchain go1.27.5` in go.mod) | 2026-12-12 (was 1.27.4 from 2026-11-28) | Language and standard library; `go tool` directive, `testing/synctest`, iterators. 1.27.5 fixes GO-2026-7037, -7038, -7039, -7049, -7051, -7052 (net/http, http2, encoding/json, mime/multipart), all reported as called by govulncheck |
| github.com/gaissmai/bart | v0.30.0 | 2026-11-28 | Longest-prefix-match trie with persistent (copy-on-write) inserts for the prefix forest |
| github.com/osrg/gobgp/v3 | v3.37.0 | 2026-11-28 | MRT (RFC 6396) and BGP message decoding of RouteViews files; must be >= v3.35.0 (CVE-2025-43970) |
| golang.org/x/sync | v0.25.0 | 2026-11-28 | `errgroup` for bounded, cancellable ingest fan-out |
| pgregory.net/rapid | v1.3.0 | 2026-11-28 | Property-based tests (`TestProp_Xxx`) |
| cloud.google.com/go/storage | v1.71.1 | 2026-11-28 | GCS evidence and segment storage; generation-match preconditions for manifest commits |
| golang.org/x/net (indirect) | v0.64.0 | 2026-12-12 (was v0.63.0) | Pulled in by cloud.google.com/go/storage; v0.64.0 fixes GO-2026-7051 and GO-2026-7052 (HTTP/2) |
| golang.org/x/crypto (indirect) | v0.60.0 | 2026-12-12 (was v0.59.0) | Required by x/net v0.64.0; no advisory of its own |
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
| Image `golang` | `golang:1.27.5` | 2026-12-12 (was 1.27.4) | Dockerfile Go build stage; security patch release, as the toolchain |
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

## GoBGP advisories

Checked on 2026-11-29 against github.com/osrg/gobgp/v3 v3.37.0 (the latest
v3), using the Go vulnerability database, OSV and the upstream fix commits.
**Re-check by 2026-12-18** (Day 24, before the evidence freeze), and whenever
a new gobgp v3 release or a new gobgp advisory appears.

Re-checked GO-2026-4736 on 2026-12-10: v3.37.0 is still the latest v3, the Go
database still lists no fixed v3 version, and `go list -deps -test ./...`
contains no gobgp `pkg/server`.

Re-checked again on 2026-12-18 (the re-check date above): v3.37.0 is still
the latest v3 on the module proxy; GO-2026-4736 (modified 2026-11-24) still
lists no fixed v3 version (only v4 4.4.0); the Go database was last
modified 2026-12-16; `go list -deps -test ./...` still contains no gobgp
`pkg/server`; `scripts/govulncheck.sh` reports no unaccepted called
vulnerability. Next re-check: whenever a new gobgp v3 release or advisory
appears.

### Accepted advisories

`scripts/govulncheck.sh` (CI step `govulncheck`, `make vuln`) fails on every
advisory the code calls except the ones listed here.

| ID | Aliases | Affected | Why accepted | Guard |
| --- | --- | --- | --- | --- |
| GO-2026-4736 | CVE-2026-30405, GHSA-4p9m-8gc4-rw2h | All gobgp v3 versions (no v3 fix; fixed in v4.4.0) | The crash is in the BGP server's FSM receive loop (`pkg/server`, `fsmHandler.recvMessageloop`, upstream commit 583080a): it re-validates an UPDATE that already failed to parse. RouteRewind never runs a BGP server; it only calls the `pkg/packet/mrt` and `pkg/packet/bgp` decoders. govulncheck flags it at module level because the v3 entry lists no symbols. Moving to v4 would break the fixed stack (gobgp/v3). | `TestMalformedUpdatesCountedNotFatal/CVE-2026-30405_NEXT_HOP_length_2` feeds the upstream crash input (issue #3305) through `mrt.ReadUpdates`: one counted error, the next record decodes. Same input seeds `FuzzReadUpdates`. |

### Other 2026 GoBGP advisories (not reported for v3 by govulncheck)

The Go database records these against gobgp/v4 only, so govulncheck does not
flag v3. The v3.37.0 code was checked by hand:

| ID | Aliases | Upstream bug | In v3.37.0? | How the MRT wrapper handles it | Regression inputs |
| --- | --- | --- | --- | --- | --- |
| GO-2026-5427 | CVE-2026-7736, GHSA-hj4w-qr9j-c4cf | uint16 underflow in the RIB entry path-attribute loop (`parseRibEntry`, fix 76d9110) | Yes: same loop in `RibEntry.DecodeFromBytes` (`attrLen -= uint16(p.Len())`, no bound) | `internal/mrt/precheck.go` (`validRIBBody`) rejects any RIB record whose attributes do not exactly fill each entry's declared length, before GoBGP runs; counted in `Errors` | `TestMalformedRIBsCountedNotFatal` (8 cases), also seeds of `FuzzReadRIB` |
| (same fix series, commit 9ce8936) | — | uint16 underflow in `BGPUpdate.DecodeFromBytes` (withdrawn routes, path attributes): reads the next section as more prefixes or attributes, a silent misparse | Yes (lines with `routelen -=` and `pathlen -=`) | `validBGPUpdate` checks that withdrawn prefixes, attributes and NLRI exactly fill their sections | `TestMalformedUpdatesCountedNotFatal` (underflow cases) |
| GO-2026-5713 | CVE-2026-37461, GHSA-wmvj-f67g-qg4g | `ParseIP6Extended` checks 8 bytes but reads 20 (fix 362cce3) | Same 8-byte check, but its only caller (`PathAttributeIP6ExtendedCommunities.DecodeFromBytes`) requires 20 bytes first, so it is unreachable from the decoders (as upstream notes) | Malformed IPv6 extended communities are a GoBGP decode error, counted in `Errors` | `..._CVE-2026-37461_IPv6_extended_communities_length_8` (UPDATE and RIB) |
| GO-2026-5198 | CVE-2026-41642, GHSA-7235-89m6-f4px | nil dereference in the server FSM after an unrecognized well-known attribute (v4.3.0 only) | Server code not used. The v3 decoder accepts the attribute as `PathAttributeUnknown` without error | The wrapper treats an unrecognized well-known attribute as an UPDATE error (RFC 4271 §6.3: session reset, routes never accepted): counted in `Errors`, nothing emitted | `..._CVE-2026-41642_*` (upstream PoC verbatim and a well-framed variant) |

Panics: GoBGP v3.37.0 also panics on some short records (e.g. a RIB body
that ends after the prefix). Every record is decoded under `recover`
(`safeDecode`), so a panic in any one record costs that record only
(`TestPanicInDecodeIsContained`, `TestGoBGPPanicIsRecovered`); user callbacks
run outside the recover. On 2026-11-29 the prechecks rejected none of the 146
downloaded RouteViews files (34.3M records, 395.6M RIB entries, 0 errors).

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
