# Goroutine inventory

Every goroutine that non-test code starts: what it does, who owns it, how it
ends and how many there can be. The project's rule: who
starts a goroutine owns it, stops it through a context or a closed channel, and
waits for it. Line numbers are as of 2026-12-23; to list the places again:

```sh
grep -rnE '^\s*go func|\bgo [a-zA-Z_.]+\(|\.Go\(|DoChan' --include='*.go' cmd internal bench | grep -v _test.go
```

"Waited" says whether the owner waits for the goroutine to finish before it
returns.

## Server (`cmd/server`)

| Where | What it does | Owner | How it exits | Waited | At most |
| --- | --- | --- | --- | :---: | --- |
| `cmd/server/main.go:71` | The poller: reads the manifest every `RR_POLL_INTERVAL` and on request, loads a newer generation, swaps it in | `run` | `pollCtx` cancelled by the shutdown step `LoaderStep` (after the HTTP drain); then closes `polled` | yes | 1 |
| `internal/api/server.go:290` | `ListenAndServe`: the accept loop | `api.Run` | `Server.Shutdown` in `DrainStep`, or a listen error; its result goes to a channel of capacity 1, so it never blocks on the send | yes | 1 |
| `internal/api/enrich.go:182` | A bulk worker of `POST /v1/enrich`: looks up its own range of the pairs | the request's handler (`lookupAll`, errgroup) | Range done, first error, or the request's context (client gone, 2 s deadline), checked every 1,024 pairs | yes | min(GOMAXPROCS, ⌈pairs/1,024⌉) ≤ 10 per request |
| `internal/api/conflicts.go:199` | One read of the conflicts files, shared by the requests that miss the cache together | `Conflicts` | The read ends, its own 10 s timeout, or `Conflicts.Stop`, called by the same shutdown step as the poller's cancel. Detached from the request on purpose: one client leaving must not fail the others | yes | 1 per (dataset, generation) being read |

The poller and the conflicts reads are cancelled together, once the HTTP drain
is over, and share the 2 s of `LoaderStep`: drain 7 s + 2 s + log flush 0.5 s =
9.5 s, under the 10 s Cloud Run allows. After `Conflicts.Stop` no read starts,
and `Conflicts.Stopped` is closed when the last has ended. "Waited" is bounded
here: if one ignored its cancel for 2 s, the step would report it by an error
and the process would end anyway. The same steps run when the listener fails.

Started by libraries for the server:

| By | What | Ends | At most |
| --- | --- | --- | --- |
| `net/http` server | One per connection, and one that watches the connection for a disconnect while a handler runs | Connection closed: by the client, `IdleTimeout` 60 s, or `Shutdown` (7 s to drain, then `Close`) | 2 per open connection; Cloud Run sends an instance at most 80 requests at a time (`--concurrency=80`) |
| `net/http` transport (Cloud Storage client) | A read and a write loop per connection | Idle timeout, or the end of the process | 2 per connection |
| `signal.NotifyContext`, `cmd/server/main.go:45` | Waits for SIGINT or SIGTERM | `stop()`, deferred | 1, and `os/signal`'s own, which stays |

`serve.Shutdown` starts none: its steps run one after another on the caller's
goroutine. Timers (`time.NewTimer` in the poller, the retry waits in
`internal/fetch`, `internal/ingest` and `internal/store`) are not goroutines.

## Ingest (`cmd/ingest`, `internal/ingest`)

All belong to `ingest.Run`, which waits for every one before it returns,
whether the run ended, failed or was cancelled. With D = decoders (default
GOMAXPROCS) and W = downloaders (default 4) there are at most D + W + 2.

| Where | What it does | Owner | How it exits | Waited | At most |
| --- | --- | --- | --- | :---: | --- |
| `internal/ingest/pipeline.go:204` | Lister: releases file indexes in order as the window (2 × D files) has room | `Run` (errgroup) | All files released, or the group's context | yes | 1 |
| `internal/ingest/pipeline.go:223` | Open stage: starts the downloads and waits for them | `Run` (errgroup) | Its input closed and its downloads done, or the group's context | yes | 1 |
| `internal/ingest/pipeline.go:238` | One download: opens a file and hands it on | the open stage (errgroup with `SetLimit`) | File handed on, or the group's context (it then closes the file) | yes | W |
| `internal/ingest/pipeline.go:258` | Decoder: turns whole files into batches for the reorder buffer | `Run` (errgroup) | Input closed, or the group's context | yes | D |

The reducer has no goroutine: it runs on the caller's, in file order.
`cmd/ingest/main.go:52` adds `signal.NotifyContext`'s goroutine, and the HTTP
source its transport's two per connection (at most W downloads at a time).

## Fetch (`cmd/fetch`, `internal/fetch`)

| Where | What it does | Owner | How it exits | Waited | At most |
| --- | --- | --- | --- | :---: | --- |
| `internal/fetch/fetch.go:173` | Downloads or verifies one file | `FetchWithTimeout` (errgroup with `SetLimit`) | File done, its retries used up, its time limit, or the caller's context | yes | `-parallel` |

`cmd/fetch/main.go:30` adds `signal.NotifyContext`'s goroutine.

## Oracle and developer CLI (`internal/oracle`, `cmd/rrtool`)

None of these run in the service.

| Where | What it does | Owner | How it exits | Waited | At most |
| --- | --- | --- | --- | :---: | --- |
| `internal/oracle/oracle.go:133` | Scans all intervals for a block of 1,024 queries | `LookupBatch` (WaitGroup) | No blocks left, or the caller's context | yes | min(workers, blocks) |
| `cmd/rrtool/racestress.go:127` | Oracle answers for a chunk of the sampled queries | `oracleAnswers` (errgroup with `SetLimit`) | Chunk done, or the group's context | yes | GOMAXPROCS |
| `cmd/rrtool/racestress.go:185` | A reader that checks lookups against the oracle | `swapStress` (WaitGroup) | `-dur` over, or the caller's context | yes | `-readers` (64) |
| `cmd/rrtool/prefetch.go:38` | Decodes table dumps, or update files, ahead of the reducer (`replay`, `oracle -size`) | `ordered`, which `prefetchReduce`'s returned function stops | All items loaded, or `stop` (or the caller's context) | yes | dump decoders (`-workers` or `-decoders`) + 2 for update files |
| `cmd/rrtool/benchingest.go:297` | Samples the heap every 20 ms | `sampleHeap`'s caller, through the function it returns | That function closes `done` | yes | 1 |
| `cmd/rrtool/gcstudy.go:212` | A load worker: lookups at a set rate | `load` (errgroup) | Duration over, or the caller's context | yes | GOMAXPROCS |
| `cmd/rrtool/staleness.go:337` | Compares one table dump with the index's answers | `errgroup` in the same function | Dump done, or the group's context | yes | `-workers` |
| `cmd/rrtool/rank2data.go:112` | Reads one file into a history of its own, then merges it under a lock | errgroup in the same function | File done, or the group's context | yes | NumCPU / 2 |
| `cmd/rrtool/rank2.go:747` | Starts the decoders below, `ahead` files in advance | errgroup in the same function | All files started, or the group's context | yes | 1 |
| `cmd/rrtool/rank2.go:754` | Decodes one update file into a channel of its own (capacity 1) | the same errgroup | File done; the send never blocks | yes | `ahead` = min(NumCPU / 2, 8) decoding at a time |
| `cmd/rrtool/day2.go:297` | Reads one table dump | errgroup with `SetLimit` | File done, or the group's context | yes | GOMAXPROCS, shared with the next two |
| `cmd/rrtool/day2.go:786` | Scans one update file for the incident's prefixes | the same errgroup | File done, or the group's context | yes | as above |
| `cmd/rrtool/day2.go:827` | Reads one of three table dumps for them | the same errgroup | File done, or the group's context | yes | as above |

`cmd/rrtool/main.go:36` adds `signal.NotifyContext`'s goroutine.

## How it is checked

- `testutil.NoLeaks` is the first line of every test of `internal/api`,
  `internal/ingest` and `internal/serve`: a goroutine that the test started,
  directly or not, and that is still there a second after the test, fails it
  with its stack. It also reads the runtime's goroutine-leak profile (Go 1.27).
- `testing/synctest` bubbles around the poller, the shutdown and the pipeline's
  cancellation fail if a goroutine is left blocked.
- `cmd/server/shutdown_test.go` runs the server's own shutdown steps with a
  conflicts read in progress: one that stops is waited for, one that hangs is
  given up on after 2 s.
- `make race-count` runs those packages 20 times under the race detector.
- `rrtool racestress` prints the goroutine count before and after its run.
