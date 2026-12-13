# RouteRewind Cloud Cost Plan & Kill Switch

RouteRewind is designed to run on Google Cloud in `us-central1` at **$0.00–$0.05/month** (expected), well under the $1/month review target and $5/month budget cap. Nothing is always on; every compute resource scales to zero.

## Hard Caps & Resource Limits

| Resource | Hard Cap / Setting | Why |
| --- | --- | --- |
| Cloud Run service `rewind` | `1 vCPU`, `1 GiB` RAM (`GOMEMLIMIT=850MiB`), request-based billing, `--min-instances=0`, `--max-instances=2`, `--concurrency=80`, `--timeout=30` | Bounds concurrent capacity to `2 × 80 = 160` in-flight requests and limits sustained instance-seconds under traffic spikes. Scales to zero when idle. |
| Request limits (in-process) | `≤ 10,000` pairs per `/v1/enrich`, `≤ 1 MiB` request body, `2 s` request deadline, `5 s` `ReadHeaderTimeout` | Bounds per-request CPU and memory so a single request cannot exhaust the 1 GiB container or hold an instance open. |
| Cloud Run ingest job (Phase 15; 4 GiB since Phase 16) | `2 vCPU`, `4 GiB` (`GOMEMLIMIT=3400MiB`), `30 min` timeout, `max-retries=1` | Prevents runaway jobs from burning vCPU-s or GiB-s. 4 GiB because the 28-day window puts a catch-up window at about 1.6-1.75 GiB, too close to 2 GiB (see "Ingest job at 4 GiB" below). |
| Cloud Scheduler (Phase 16) | `0 */6 * * *` UTC (4 runs/day) | Caps scheduled ingest invocations to ~120/month. |
| Cloud Storage versioning + lifecycle | Object versioning on. Delete only **non-current** versions under `segments/prod/` and `state/prod/` 2 days after they stop being current (`isLive: false`, `daysSinceNoncurrentTime: 2`). The ingest job deletes generations older than `N-2`. See "Storage lifecycle rule" below | Keeps stored data (~0.8 GB normal, ~2.2 GB worst case) under the 5 GB-month `us-central1` free tier without ever deleting the live segment. |
| Artifact Registry cleanup | Keep `5` most recent versions per package; delete older | Keeps container image storage (`5 × ~25 MB ≈ 125 MB` + k6) under the 0.5 GB free tier. |
| Budget alerts | `$5/month` budget with alerts at `20%` (`$1.00`), `50%` (`$2.50`), and `100%` (`$5.00`) | Early warning (note: Cloud Billing data can lag by several hours, so the hard caps above are the primary protection). |

## Storage lifecycle rule

`scripts/gcp-bootstrap.sh` turns on object versioning for the bucket and sets
one lifecycle rule:

```json
{"action": {"type": "Delete"},
 "condition": {"isLive": false, "daysSinceNoncurrentTime": 2,
               "matchesPrefix": ["segments/prod/", "state/prod/"]}}
```

- **The live object never matches.** `isLive: false` matches only non-current
  versions. With versioning on, overwriting or deleting an object turns its
  old bytes into a non-current version instead of removing them. Two days
  later the rule removes that version. The object the server reads is always
  current, however old it is.
- **Why it changed (2026-12-06):** the previous rule was `age: 2` on the same
  prefixes. It matched every object, the live one included. It deleted
  `segments/prod/sample.rrwd` (uploaded 2026-12-02), and the next deploy failed
  its startup probe with `store: not found`. The segment was re-uploaded with
  `make upload-sample` and the deploy re-run.
- **What it costs:** an overwritten generation is kept for at most 2 days as a
  non-current version, then for the bucket's 7-day soft-delete window. With
  one ~35 MB sample segment, and generations of ~240 MB once ingest runs, this
  stays within the 0.8–2.2 GB estimate below. It also stays within the 5
  GB-month free tier.
- **What it no longer does:** it does not remove a live object that nothing
  references, such as an orphan segment uploaded by a job killed before its
  manifest commit (F1). Orphans are deleted by the ingest job's
  generation cleanup after each commit (Phase 15): every segment and state
  object of generation `<= N` that the manifest does not name.

## Cost Arithmetic

### Expected Monthly Usage (`us-central1`)

- **Cloud Run service (request-based):** `30 active hours × 1 vCPU, 1 GiB = 108,000 vCPU-s` and `108,000 GiB-s`, `< 100,000 requests` → **$0.00** (free tier: `180,000 vCPU-s`, `360,000 GiB-s`, `2,000,000 requests`).
- **Cloud Run jobs (ingest + k6):** `4/day × 30 days × 400 s × 2 vCPU = 96,000 vCPU-s` and `× 4 GiB = 192,000 GiB-s` (plus k6 `≤ 3,000 vCPU-s`) → **$0.00** (jobs free tier: `240,000 vCPU-s`, `450,000 GiB-s`). See "Ingest job at 4 GiB" below.
- **Cloud Storage:** `3 kept generations × (193 + 50) MB + incident + results ≈ 0.8 GB-month`, `~1,200 Class A ops` → **$0.00** (free tier: `5 GB-month`, `5,000 Class A ops`, `50,000 Class B ops` in `us-central1`).
- **Same-region transfer:** Cloud Storage → Cloud Run and Cloud Run k6 job → service in `us-central1` → **$0.00** (free within region).
- **Internet egress:** Console and API responses outside North America (`~0.1 GB`) → **~$0.01–$0.05/month**.
- **Artifact Registry / Secret Manager / Scheduler / Monitoring:** `≤ 0.2 GB` images (`0.5 GB` free), `1` secret (`6` free), `1` scheduler job, built-in Cloud Run dashboard (`$0`) → **$0.00**.

### Ingest job at 4 GiB (Phase 16, 2026-12-14)

Why: the 28-day backfill made the segment 68 MB (the 10-day one was 56 MB;
the reducer state stays 109 MB). The 10-day window peaked at 1.56 GiB under
the 2 GiB limit (results/concurrency.md), so a 30-hour catch-up window over
28 days is estimated at 1.6-1.75 GiB. A local measurement (`ingest
incremental -source http -max-span 30h`, `GOMAXPROCS=2`) showed 1.27 GiB
while still reducing; it could not finish before the catch-up had to start.
The job went to `4 GiB` / `2 vCPU` with `GOMEMLIMIT=3400MiB`.

Job seconds per month at 4 GiB / 2 vCPU (one month that includes the
catch-up):

| Part | Runs | Seconds each | Job seconds | vCPU-s | GiB-s |
| --- | ---: | ---: | ---: | ---: | ---: |
| Steady state, every 6 h, 6 h windows (190 s fixed + 28.7 s per input hour, rounded up) | 120 | 400 | 48,000 | 96,000 | 192,000 |
| One-off catch-up, Dec 5 to Dec 14, 30 h windows | 8 | 1,400 | 11,200 | 22,400 | 44,800 |
| Temporary 30-minute schedule left on one day after the catch-up | 48 | 200 | 9,600 | 19,200 | 38,400 |
| k6 load test | | | | 3,000 | 3,000 |
| **Total** | | | | **140,600** | **278,200** |

Free tier for jobs: 240,000 vCPU-s and 450,000 GiB-s, so the expected month
costs **$0.00**. Worst case, every 6-hour run takes 900 s: 216,000 + 22,400 +
19,200 + 3,000 = 260,600 vCPU-s (20,600 over, × $0.000018 = $0.37) and
432,000 + 44,800 + 38,400 + 3,000 = 518,200 GiB-s (68,200 over, × $0.000002
= $0.14): **about $0.51/month**, under the $1 review target. (Instance-based
list prices in us-central1; check the Cloud Run pricing page.)

The temporary 30-minute schedule must not stay on: each run publishes a
generation (about 200 s at 2 vCPU, 4 GiB), 48 a day, which is 19,200 vCPU-s
and 38,400 GiB-s a day. Left on for a month it alone would use 576,000
vCPU-s, about **$6/month** over the free tier. Restore the 6-hourly schedule
the same day the catch-up ends.

### Worst-Case Spend Arithmetic (Sustained Flood)

Hard caps bound active instances (`max-instances=2`), not total request count:

1. **Time to exhaust service free tier:** At `2` instances constantly active, consumption is `2 vCPU-s/s` (`172,800 vCPU-s/day`) and `2 GiB-s/s` (`172,800 GiB-s/day`). The `180,000 vCPU-s` monthly free tier is exhausted in **~1.04 days** (`180,000 / 172,800`).
2. **Daily compute cost after free tier:**
   - `172,800 vCPU-s/day × $0.000024/vCPU-s ≈ $4.15/day` (or `$0.0000265` combined `vCPU + GiB` rate `× 172,800 ≈ $4.58/day`: `172,800 × ($0.000024 + $0.0000025) = $4.58/day`).
3. **Request cost after 2M free requests:** `$0.40 per million requests` (e.g., `160 req/s` sustained is `~13.8M requests/day ≈ $5.53/day`, though most flood traffic gets rejected if concurrency saturates).
4. **Control:** Acting on the **$1.00** alert within ~24 hours and engaging the kill switch keeps total spend well inside the $5 budget.

## Kill Switch

To immediately stop public traffic, pause scheduled ingestion, and cancel running jobs:

```bash
make killswitch
# or: scripts/killswitch.sh
```

What `scripts/killswitch.sh` does:
1. Sets Cloud Run service `rewind` ingress to `internal` (blocks all public internet traffic at the Google front end).
2. Removes the `allUsers` `roles/run.invoker` IAM binding from `rewind`.
3. Pauses every `ENABLED` Cloud Scheduler job in the region and records the paused job names in `.killswitch-state` (gitignored).
4. Cancels any currently running Cloud Run job executions in the region.

To reverse the kill switch and restore normal operation:

```bash
scripts/killswitch.sh --undo
```

## Post-Session Verification & Teardown

Run the stop checklist after every cloud work session:

```bash
make stop-check
```

And check **Cloud Console → Billing → Reports** (daily spend should be under `$0.10`).

To tear down all runtime resources (service, jobs, scheduler jobs, Artifact Registry images, and bucket) while preserving the project, billing budget, secret, and WIF configuration:

```bash
scripts/teardown.sh --yes
```
