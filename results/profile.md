# CPU of the service by step, with and without reloads

`cloud`: Cloud Run service `rewind` (1 vCPU, 1 GiB) in us-central1; traffic from job k6-load in us-central1, mixed.js, execution segment 0:1/5
(execution `k6-load-5z92j`); profiles from `/debug/pprof/profile` (100 samples a CPU-second), 2026-12-26.
Files: `results/raw/pprof/2026-12-26-*`. Written by `go run ./cmd/rrtool profilereport`.

## The captures

| Capture | Forced swaps | Reload running (s) | Point lookups | Bulk requests | CPU (s) | Share of one vCPU | Point p99, Cloud Run (ms) |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `quiet1` | 0 | 0.0 of 25 | 986 | 25 | 3.00 | 12% | 19.31 |
| `reload1` | 4 | 14.8 of 25 | 1000 | 25 | 12.59 | 50% | 137.94 |
| `quiet2` | 0 | 0.0 of 25 | 1000 | 25 | 4.20 | 17% | 52.21 |
| `reload2` | 4 | 14.2 of 25 | 1000 | 25 | 9.59 | 38% | 128.28 |

## Where the CPU went

Both captures of a kind together: 50 s each kind. Every sample is in exactly one row.

| Step | No reload (CPU s) | Share | With reloads (CPU s) | Share |
| --- | --- | --- | --- | --- |
| Reload: download (TLS, HTTP/2, copy into the arrays) | 0.00 | 0.0% | 7.40 | 33.4% |
| Reload: CRC | 0.00 | 0.0% | 0.13 | 0.6% |
| Reload: bart rebuild | 0.00 | 0.0% | 1.80 | 8.1% |
| Reload: validation | 0.00 | 0.0% | 1.76 | 7.9% |
| Bulk: reading the request from the socket | 0.13 | 1.8% | 0.70 | 3.2% |
| Bulk: JSON decoding | 0.72 | 10.0% | 1.11 | 5.0% |
| Bulk: the 10,000 lookups | 1.36 | 18.9% | 1.93 | 8.7% |
| Bulk: JSON encoding | 1.79 | 24.9% | 2.55 | 11.5% |
| Bulk: response writing | 0.16 | 2.2% | 0.20 | 0.9% |
| Bulk: other | 0.03 | 0.4% | 0.14 | 0.6% |
| Point lookups, whole request | 0.22 | 3.1% | 0.19 | 0.9% |
| Writing the request log lines | 0.15 | 2.1% | 0.54 | 2.4% |
| Garbage collection | 0.98 | 13.6% | 1.21 | 5.5% |
| The profiler itself | 0.00 | 0.0% | 0.00 | 0.0% |
| Go scheduler, other requests and the rest | 1.66 | 23.1% | 2.52 | 11.4% |
| **Total** | **7.20** | 100% | **22.18** | 100% |

## One bulk request (10,000 pairs), from the no-reload captures

| Step | CPU (ms) | Share |
| --- | --- | --- |
| reading the request from the socket | 3 | 3.1% |
| JSON decoding | 14 | 17.2% |
| the 10,000 lookups | 27 | 32.5% |
| JSON encoding | 36 | 42.7% |
| response writing | 3 | 3.8% |
| other | 1 | 0.7% |
| **Total, without garbage collection** | **84** | 100% |

One point lookup request took 0.11 ms of CPU.

## One reload, from the captures with reloads

| Step | CPU (s) | Share |
| --- | --- | --- |
| download (TLS, HTTP/2, copy into the arrays) | 0.93 | 66.7% |
| CRC | 0.02 | 1.2% |
| bart rebuild | 0.23 | 16.2% |
| validation | 0.22 | 15.9% |
| **Total, without garbage collection** | **1.39** | 100% |

Garbage collection, with reloads less without: 0.03 s per reload.

## Reading these numbers

- The traffic is a fifth of the load test's. Reloads were forced back to back in the reload captures (8 of them);
  in production there is one every 6 hours.
- A sample counts CPU in use, not time waited. A request that waits while another step holds the CPU shows up only
  as the other step's samples.
- Two captures of each kind, 25 s each: read the shares as rough.
