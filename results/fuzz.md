local · 13th Gen Intel(R) Core(TM) i5-13450HX · nproc=16 · go1.27.4 linux/amd64

# Fuzzing (R51)

R51: fuzz targets for the MRT wrapper, segment loader and API parsers; 30 s
each in CI, >= 1 CPU-hour each locally before v1.0. This file records the
MRT wrapper runs. Raw logs: `results/raw/fuzz/`. Runner: `scripts/fuzz-long.sh`.

## Long runs, MRT wrapper (2026-11-29)

Code under test: commit `4bb3574` (the top-up runs logged commit `9f74c45`,
which changes only results and scripts; the Go code is identical). Each run:
`go test -fuzz` for 7 min (top-ups: 3 min) with 12
workers and Go's default minimization budget (`-fuzzminimizetime=60s`, i.e.
`FUZZMINIMIZETIME=60s`), starting from the corpus accumulated in the local
Go fuzz cache by earlier runs. CPU time is measured by `/usr/bin/time` over
`go test` and all its descendants (coordinator and the 12 worker processes),
after a separate build step so compilation is not counted.

| Target | Started (UTC) | Wall | CPU user + sys | of which user | Executions | Exec/s (avg) | Corpus at start | New interesting | Failures |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `FuzzReadRIB` | 2026-11-29 16:58:08 | 7 min 2 s | **1.254 CPU-h** (2940 s + 1574 s) | 0.817 CPU-h | 7,226,511 | 17,130 | 290 | 61 | none |
| `FuzzReadUpdates` | 2026-11-29 17:05:11 | 7 min 2 s | **1.253 CPU-h** (2942 s + 1571 s) | 0.817 CPU-h | 17,958,934 | 42,560 | 749 | 210 | none |
| `FuzzReadRIB` top-up | 2026-11-29 17:23:40 | 3 min 2 s | 0.522 CPU-h (1204 s + 674 s) | 0.334 CPU-h | 2,464,975 | 13,570 | 351 | 12 | none |
| `FuzzReadUpdates` top-up | 2026-11-29 17:26:44 | 3 min 3 s | 0.539 CPU-h (1309 s + 631 s) | 0.364 CPU-h | 3,778,243 | 20,680 | 959 | 19 | none |

The top-ups continue from the corpus the first runs left, so the two runs of
a target are one campaign. Totals:

| Target | CPU user + sys | of which user | Executions | New interesting | Failures |
| --- | --- | --- | --- | --- | --- |
| `FuzzReadRIB` | **1.776 CPU-h** | **1.151 CPU-h** | 9,691,486 | 73 | none |
| `FuzzReadUpdates` | **1.792 CPU-h** | **1.181 CPU-h** | 21,737,177 | 229 | none |

Raw logs: `results/raw/fuzz/FuzzReadRIB-20261129T165806Z.log`,
`results/raw/fuzz/FuzzReadUpdates-20261129T170510Z.log`,
`results/raw/fuzz/FuzzReadRIB-20261129T172339Z.log`,
`results/raw/fuzz/FuzzReadUpdates-20261129T172642Z.log`.

What each execution checks (internal/mrt/fuzz_test.go): no panic escapes
`ReadUpdates` / `ReadRIB`; every emitted prefix is valid and canonical
(`Masked`); the reader never claims more decoded bytes than the input has;
and one input allocates at most 2 MiB (measured with `runtime.ReadMemStats`,
inputs capped at 32 KiB). Seeds: the first 4 KB of each real fixture
(`internal/mrt/testdata/fuzz/`) plus the malformed advisory records of
`malformed_test.go` (8 UPDATE, 8 RIB).

Notes:

- About 35% of the CPU time is kernel time. The allocation check calls
  `runtime.ReadMemStats`, which stops the world on every execution, and Go's
  fuzz workers exchange inputs with the coordinator through shared memory.
  The first runs alone gave 0.82 user CPU-hours per target, so each target
  was topped up; with the top-ups, user CPU alone is over 1 hour (1.15 and
  1.18 CPU-h).
- Executions per second drop while a worker minimizes a new input (default
  60 s budget); see the CI note below.
- A new-interesting input only adds coverage; none failed. No failing input
  was written to `testdata/fuzz/`.

## Findings in Phase 1 (development, not the long runs)

| Finding | Where | Outcome |
| --- | --- | --- |
| GoBGP v3.37.0 panics on short RIB records (e.g. a body that ends after the prefix: `Rib.DecodeFromBytes` slices past the end) | upstream, `pkg/packet/mrt` | Every record is decoded under `recover`; the structural precheck now rejects these before GoBGP. Regression: `TestGoBGPPanicIsRecovered`, `TestMalformedRIBsCountedNotFatal`. Not yet reported upstream (E17). |
| uint16 underflow in GoBGP v3 length loops (`BGPUpdate`, `RibEntry`): silent misparse, no error | upstream; fixed only in v4 (CVE-2026-7736 and gobgp 9ce8936) | `internal/mrt/precheck.go`; see `docs/VERSIONS.md`, "GoBGP advisories" |
| Short CI fuzz runs barely fuzzed: `FuzzReadRIB` did 38 execs in 30 s, every worker minimizing kilobyte inputs | `scripts/fuzz-short.sh` | CI bounds minimization to 5000 tries (`FUZZMINIMIZETIME=5000x`) and the RIB malformed seeds are small; CI now runs about 1.1M execs per MRT target |

## R51 status

| Target | CI 30 s | >= 1 CPU-hour locally |
| --- | --- | --- |
| MRT `FuzzReadUpdates` | yes | yes, 1.792 CPU-h user + sys, 1.181 user only (2026-11-29) |
| MRT `FuzzReadRIB` | yes | yes, 1.776 CPU-h user + sys, 1.151 user only (2026-11-29) |
| Segment loader | target not written yet | — |
| State loader | target not written yet | — |
| API parsers | target not written yet | — |

R51 asks for the >= 1 CPU-hour runs "before v1.0"; the MRT runs should be
repeated on the final code before the evidence freeze (Day 24, 2026-12-18):
`FUZZMINIMIZETIME=60s scripts/fuzz-long.sh ./internal/mrt FuzzReadRIB 7m 12`.
