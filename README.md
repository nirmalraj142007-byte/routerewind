# RouteRewind

**Which network announced this IP address at that moment?** RouteRewind answers from RouteViews BGP data, to the
second, for any time in a 28-day window. It is written in Go, with a web console and an HTTP API ([docs/api.md](docs/api.md)).

- **Exact answers.** It keeps every origin change instead of periodic snapshots. For the 2018 Route 53 hijack it gives
  11:05:41 to 13:01:42 UTC; CAIDA's daily snapshot file shows only Amazon ([results/incident.md](results/incident.md)).
- **Checked for correctness.** 0 wrong answers in 10,100,000 queries against a separate brute-force implementation
  ([results/oracle.txt](results/oracle.txt)). Replayed state agrees with the collector's own table dumps on 99.96% of
  routes; 3 of 336 dumps fall below the 99.9% target ([results/replay.md](results/replay.md)).
- **Running live.** One service on Google Cloud Run, with new data every 6 hours and no restart to load it. A cold start
  took at most 4.54 s in 10 tries ([results/coldstart.md](results/coldstart.md)). In the load test the steady p99 of a
  lookup was 40.74 ms in Cloud Run's log, over its 25 ms target ([results/load.md](results/load.md)).

**Limits.** IPv4 only, from one collector with 17 listed peers. The oracle reads the same parsed data, so it cannot see a
parsing error. The speed baselines were written by this project and nobody outside has reviewed them
([results/FAIRNESS.md](results/FAIRNESS.md)). Speed and memory figures are in [results/scaling.md](results/scaling.md)
and [results/gc.md](results/gc.md).

## Detector ranking v2 (draft, Phase 17B)

`rrtool rank2` ranks the detector's conflicts by v2.3 (`docs/design.md`,
DDR-14): unrelated first (no AS-path link, no CAIDA provider-customer
link, no shared CAIDA organisation between the new and the covering
origin), then novel (new origin never seen under the covering prefix,
with a 3-day lookback), then how many peers carried it within 60 s.
Training: the three training hijacks rank 7, 1 and 2 at 60 s (DDR-13: 2,580,
2,946 and 3,755). That is in-sample; two held-out incidents are the test.

Best rank of a hijack row, with a bar of 10:

| Incident | Role | Ranking | Best rank | |
| --- | --- | --- | --- | --- |
| 2018 Route 53 | blind run | v1 (DDR-13) | 2,580 of 2,861 (first reported as 2,585 of 2,866, see the [erratum](results/detector.md#erratum-2026-12-18)) | missed |
| 2021 Vodafone | held out | v2.3 | 4 | met |
| 2017 DV-LINK | held out | v2.3 | 25 | missed |

Two incidents are a test, not a detection rate. On 2017 the older v1 did
better than v2.3: it ranked a hijack row first.

Limits:

- **Ordinary days are noisy.** On each of three ordinary days, 51-64
  conflicts are unrelated, novel more-specifics seen by at least 16 of 17
  peers (61-69 before CAIDA and the lookback). They fill the top of the
  list in start-time order; a hijack seen by only a few peers ranks below
  them.
- **RPKI and IRR are left out for time.** They are the next signal to add.

## Data and attribution

Routing data: University of Oregon RouteViews Project, CC BY 4.0.

The CAIDA AS Relationships Dataset, 2018-04-01, 2020-01-01 and 2026-11-01
snapshots (serial-1), https://www.caida.org/catalog/datasets/as-relationships/

The CAIDA AS Organizations Dataset, 2017-04-01, 2018-01-01, 2020-01-01,
2021-01-01 and 2026-11-01 snapshots,
https://www.caida.org/catalog/datasets/as-organizations
doi:10.21986/CAIDA.DATA.AS-TO-ORG-MAPPING

The CAIDA files used (names, URLs, SHA-256) are listed in `data/lock.json`;
which snapshot each window uses is fixed in DDR-14.
