# Fair baselines checklist (Phase 9R)

Unfilled pre-benchmark fairness checklist for Phase 9R, matching `docs/blueprint.md` §10 ("Fair baselines") and DDR-8.

- [ ] Same `[]reduce.Change` stream used as input for every structure (RouteRewind `index.Index`, B0' `MapSlices`, B2b `Checkpoint`, B2, and B3 `Series`)
- [ ] Same saved query files (`results/raw/queries-{size}.bin`) and RNG seed used across all structures
- [ ] B0' (`MapSlices`) built with exact slice capacities (pass 1 counts events per prefix, pass 2 allocates exact capacity and appends)
- [ ] B0' (`MapSlices`) probes only prefix lengths present in the dataset (`lens4` / `lens6`), longest first
- [ ] B2b (`Checkpoint`) parameter `k` swept over at least `{1k, 10k, 100k, 1M}` (plus any `k` needed to match RouteRewind's memory) and reported as a memory-vs-latency frontier
- [ ] B2 (per-event copy-on-write) measured only at 1 and 3 days with an out-of-memory guard; any value beyond 3 days labelled `extrapolated`
- [ ] Same `index.Event` type (`8` bytes, pointer-free) and shared interned origin sets (`Set` IDs) used across structures
- [ ] Memory (`Bytes()`) measured by one shared helper (`baseline.MeasureBytes`: `runtime.GC()` twice before and after construction, `MemStats.HeapAlloc` delta) for every structure
- [ ] `GOMAXPROCS` and machine specs (`results/raw/machine.txt`: CPU, RAM, OS, Go version, CPU governor, AC power) recorded
- [ ] No debug or `-race` flags enabled during benchmark runs
- [ ] Warm-up performed before timing
- [ ] B0 linear scan (`internal/oracle`) used only as the correctness oracle, never in any speed-up ratio
