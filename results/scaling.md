# Scaling from 1 to 28 days

`local`: WSL2, i5-13450HX, 7.6 GiB RAM, Go 1.27.5, GOMAXPROCS=16, GOMEMLIMIT=5GiB, on mains, 2026-12-22.
Written by hand from `results/raw/bench/2026-12-22-scaling-{local,benchstat}.txt` (`make bench SIZES=1,3,7,14,28
COUNT=10 LABEL=scaling`) and `…-latency-{1d,3d,28d}-local.txt`. Everything here is measured. The B2b memory guard
refused no k at any size.

**Sizes.** Each is the *first* N days from 2026-11-07, not a suffix of the window as blueprint §10 says; 1, 3 and 7
days existed in that form. The 14-day input was cut from the 28-day one (`bench.Truncate`); cutting 1, 3 and 7 days
the same way gives the existing files byte for byte.

Median time per lookup of 10 runs (headline mix) and retained memory:

| days | events | rr | B0' | B2b k=1k | B2b k=1M | B2 |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | 1,202,840 | 294 ns, 67.5 MB | 1,742 ns, 144.6 MB | 2.43 µs, 90.8 MB | 537 µs, 65.8 MB | 843 ns, 239.0 MB |
| 3 | 1,399,534 | 322 ns, 69.4 MB | 1,679 ns, 146.2 MB | 2.76 µs, 164.4 MB | 760 µs, 69.0 MB | 1,300 ns, 1,375.0 MB |
| 7 | 1,729,694 | 303 ns, 73.2 MB | 1,695 ns, 149.0 MB | 3.12 µs, 307.3 MB | 1,281 µs, 74.5 MB | not run (R43) |
| 14 | 2,418,914 | 310 ns, 79.9 MB | 1,709 ns, 154.7 MB | 3.53 µs, 560.4 MB | 1,506 µs, 100.7 MB | not run (R43) |
| 28 | 4,085,727 | 329 ns, 95.5 MB | 1,682 ns, 168.2 MB | 4.05 µs, 1,123.0 MB | 1,734 µs, 153.2 MB | not run (R43) |

- **Every structure makes 0 allocations per lookup** at every size.
- **rr against B0'.** Both binary-search a prefix's own timeline, so both are flat: with 3.4 events per prefix at 28
  days, log m is tiny. The index's 5.1× to 5.9× comes from finding the prefix (one trie lookup and a walk to its
  covers, against one hash probe per prefix length present), not from the binary search.
- **Memory against B0'** falls from 2.14× to 1.76×, and will go on falling: between 1 and 28 days each added event
  cost the index 9.7 bytes and B0' 8.2. The saving is per prefix, not per event.
- **B2b** trades one for the other. Small k grows with the window (k = 1k: 11.8× the index's memory at 28 days, 12×
  its time); large k replays up to k events per lookup. At 28 days no k reaches the index's memory.
- **Whole table at one instant** (DDR-1's cost, W18): median 3.97 ms for 1,207,450 prefixes on one goroutine
  (`2026-12-22-fulltable-local.txt`). This is set ids into an array, in cache-friendly order, not a rendered table.
- **Go changed** from 1.27.4 to 1.27.5 since the 2026-12-07 results, and the index gained peer counts, so compare
  sizes within this file, not across dates.
