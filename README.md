# routerewind

## Detector ranking v2 (draft, Phase 17B)

`rrtool rank2` ranks the detector's conflicts by v2.3 (`docs/design.md`,
DDR-14): unrelated first (no AS-path link, no CAIDA provider-customer
link, no shared CAIDA organisation between the new and the covering
origin), then novel (new origin never seen under the covering prefix,
with a 3-day lookback), then how many peers carried it within 60 s.
Training: the three training hijacks rank 7, 1 and 2 at 60 s (DDR-13: 2,580,
2,946 and 3,755). That is in-sample; two held-out incidents are the test.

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
