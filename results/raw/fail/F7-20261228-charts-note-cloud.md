# F7: the two Cloud Run charts

`F7-20261228-instances-cloud.png` (container instances) and `F7-20261228-requests-cloud.png` (requests per second) are
the operator's screenshots of the Cloud Run console, taken for the second F7 run of 2026-12-28. Times are IST (UTC+5:30).
The charts show the time of day but not the date.

- **The crash was at 19:30:35 IST** (14:00:35 UTC, `F7-2026-12-28-cloud.log`).
- **No dip is visible, because the charts hold one sample a minute.** The service recovered 4.2 s after the first error,
  and one request failed. Both are too small for a one-minute sample.
- So the charts show the load around the crash, not the crash itself. The evidence for the crash and the recovery is the
  log and the k6 summary `F7-2026-12-28.2-cloud.json`.
