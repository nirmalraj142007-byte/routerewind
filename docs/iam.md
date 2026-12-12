# RouteRewind IAM & Least-Privilege Policy

Each runtime component and automation workflow uses a dedicated service account with only the permissions required for its job. No service-account keys exist; GitHub Actions authenticates through Workload Identity Federation.

> Note: GCP requires service account IDs to be 6–30 characters, so `rr-k6` and `rr-ci` from `docs/blueprint.md` §11 are provisioned as `rr-k6-load` and `rr-ci-cd`.

## Role Rationale (One Line per Account)

- **`rr-server`**: Needs `roles/storage.objectViewer` on the bucket to stream immutable segment objects at startup and during polls, and `roles/secretmanager.secretAccessor` on `rr-admin-token` to mount the admin Bearer token into Cloud Run without storing it in code or repo config.
- **`rr-ingest`**: Needs `roles/storage.objectUser` on the bucket so the ingest job can upload new segments/state, perform compare-and-swap updates on `manifest.json`, and delete generations older than `N-2`.
- **`rr-scheduler`**: Holds only `roles/run.invoker` on the `rr-ingest` Cloud Run job (bound by `scripts/scheduler.sh`), so Cloud Scheduler job `rr-ingest-6h` can call the Cloud Run Admin API's `jobs.run` with an OAuth token of this account; it can run no other job or service.
- **`rr-k6-load`**: Needs `roles/storage.objectCreator` conditioned on `resource.name.startsWith("projects/_/buckets/<BUCKET>/objects/results/")` so the load-test job can write k6 summaries only under `results/` without reading or overwriting serving segments or manifests.
- **`rr-ci-cd`**: Needs project-level `roles/run.developer` and `roles/artifactregistry.writer` plus `roles/iam.serviceAccountUser` on `rr-server`, `rr-ingest`, and `rr-k6-load` (and `roles/iam.workloadIdentityUser` from the GitHub OIDC `principalSet`) so GitHub Actions can push images and deploy revisions/jobs without broad project editor/owner privileges.

## Project IAM Policy (`gcloud projects get-iam-policy`)

```yaml
bindings:
- members:
  - serviceAccount:service-133337354934@gcp-sa-artifactregistry.iam.gserviceaccount.com
  role: roles/artifactregistry.serviceAgent
- members:
  - serviceAccount:rr-ci-cd@routerewind.iam.gserviceaccount.com
  role: roles/artifactregistry.writer
- members:
  - serviceAccount:service-133337354934@gcp-sa-cloudscheduler.iam.gserviceaccount.com
  role: roles/cloudscheduler.serviceAgent
- members:
  - serviceAccount:service-133337354934@containerregistry.iam.gserviceaccount.com
  role: roles/containerregistry.ServiceAgent
- members:
  - serviceAccount:133337354934-compute@developer.gserviceaccount.com
  role: roles/editor
- members:
  - user:nirmalraj142007@gmail.com
  role: roles/owner
- members:
  - serviceAccount:service-133337354934@gcp-sa-pubsub.iam.gserviceaccount.com
  role: roles/pubsub.serviceAgent
- members:
  - serviceAccount:rr-ci-cd@routerewind.iam.gserviceaccount.com
  role: roles/run.developer
- members:
  - serviceAccount:service-133337354934@serverless-robot-prod.iam.gserviceaccount.com
  role: roles/run.serviceAgent
etag: BwZhpmfj4NA=
version: 1
```

## Bucket IAM Policy (`gcloud storage buckets get-iam-policy`)

```yaml
bindings:
- members:
  - projectEditor:routerewind
  - projectOwner:routerewind
  role: roles/storage.legacyBucketOwner
- members:
  - projectViewer:routerewind
  role: roles/storage.legacyBucketReader
- members:
  - projectEditor:routerewind
  - projectOwner:routerewind
  role: roles/storage.legacyObjectOwner
- members:
  - projectViewer:routerewind
  role: roles/storage.legacyObjectReader
- condition:
    expression: resource.name.startsWith("projects/_/buckets/routerewind-rr/objects/results/")
    title: results-prefix-only
  members:
  - serviceAccount:rr-k6-load@routerewind.iam.gserviceaccount.com
  role: roles/storage.objectCreator
- members:
  - serviceAccount:rr-ingest@routerewind.iam.gserviceaccount.com
  role: roles/storage.objectUser
- members:
  - serviceAccount:rr-server@routerewind.iam.gserviceaccount.com
  role: roles/storage.objectViewer
etag: CAU=
```

## Secret & Service-Account-Level Bindings

```yaml
# Secret: rr-admin-token
bindings:
- members:
  - serviceAccount:rr-server@routerewind.iam.gserviceaccount.com
  role: roles/secretmanager.secretAccessor

# Service account: rr-server@routerewind.iam.gserviceaccount.com
bindings:
- members:
  - serviceAccount:rr-ci-cd@routerewind.iam.gserviceaccount.com
  role: roles/iam.serviceAccountUser

# Service account: rr-ingest@routerewind.iam.gserviceaccount.com
bindings:
- members:
  - serviceAccount:rr-ci-cd@routerewind.iam.gserviceaccount.com
  role: roles/iam.serviceAccountUser

# Service account: rr-k6-load@routerewind.iam.gserviceaccount.com
bindings:
- members:
  - serviceAccount:rr-ci-cd@routerewind.iam.gserviceaccount.com
  role: roles/iam.serviceAccountUser

# Service account: rr-ci-cd@routerewind.iam.gserviceaccount.com
bindings:
- members:
  - principalSet://iam.googleapis.com/projects/133337354934/locations/global/workloadIdentityPools/github/attribute.repository/nirmalraj142007-byte/routerewind
  role: roles/iam.workloadIdentityUser
```
