# Pre-registered predictions (V33)

Committed before any benchmark code is written or run. Where the review and
author recomputation disagree, both are registered.

| # | Prediction |
| --- | --- |
| P1 | E over 28 days (Day-2 peer set): 5–30M; if < 5M, the all-full-feed-peers fallback applies |
| P2 | Lookup p99 vs B0' at 28 days: review 1.5–5× faster; my estimate 1–3× |
| P3 | Memory vs B0': review 2–4× less; my estimate 0.8–1.3× (§5) |
| P4 | GC mark CPU vs B0' under the same load: ≥ 5× less |
| P5 | Allocations per lookup: 0 for RouteRewind and B0' |
| P6 | B2b at memory ≤ RouteRewind's: p99 ≥ 10× slower |
| P7 | B2 at 3 days: ≥ 20× RouteRewind's memory (measured) |
| P8 | In-process p50 ≤ 1 µs, p99 ≤ 5 µs; bulk ≥ 2M lookups/s on 8 cores |
| P9 | Detector: hijack /24s at rank ≤ 10 under DDR-13; N between 100 and 100,000 |
| P10 | Start delta vs 11:05:41 ≤ 60 s; end delta ≤ 300 s vs \~12:55 |
| P11 | 2-hourly snapshots: the 12:00 dump shows AS10297; off by up to \~65 min (12:55 → 14:00) |
| P12 | Replay agreement ≥ 99.9% |
| P13 | Cloud: cold start p99 ≤ 6 s; warm p99 ≤ 25 ms; swap-window p99 ≤ 1.5× steady; 429s = 0 in the ramp; peak swap memory ≤ 850 MiB |
| P14 | Decode speed-up ≥ 3× at 4 workers, ≥ 5× at 8 |
| P15 | Daily-snapshot error < 0.1% over the query mix; > 50% for queries inside the hijacked /24s during the hijack |

What would embarrass me (kept and updated): RouteRewind within 1.2× of B0' on latency, memory and GC at once (then ship B0' and say so); the hijack ranked worse than 50th; replay agreement < 99%; the hijack not visible at all.

Measured on Day 2/4: E per day = 115944 (excluding 1172918 baseline changes; projected 28-day E = 3246432).
