#!/usr/bin/env bash
# Idempotent GCP bootstrap for RouteRewind.
# Reads PROJECT_ID, REGION, BUCKET, GITHUB_REPO from .env.gcp.
set -euo pipefail

cd "$(dirname "$0")/.."

if [[ ! -f .env.gcp ]]; then
  echo "ERROR: .env.gcp not found in $(pwd)" >&2
  exit 1
fi

set -a
# shellcheck disable=SC1091
source .env.gcp
set +a

: "${PROJECT_ID:?PROJECT_ID must be set in .env.gcp}"
: "${REGION:?REGION must be set in .env.gcp}"
: "${BUCKET:?BUCKET must be set in .env.gcp}"
: "${GITHUB_REPO:?GITHUB_REPO must be set in .env.gcp}"

created=0

report_exists() {
  printf '%s: exists\n' "$1"
}

report_created() {
  printf '%s: created\n' "$1"
  created=$((created + 1))
}

retry_iam() {
  local attempt=1
  local max_attempts=5
  while true; do
    if "$@"; then
      return 0
    fi
    if [[ "$attempt" -ge "$max_attempts" ]]; then
      return 1
    fi
    sleep $((attempt * 2))
    attempt=$((attempt + 1))
  done
}

# Cache currently enabled APIs so checks are fast and idempotent.
enabled_apis="$(gcloud services list --enabled --project="$PROJECT_ID" --format='value(config.name)')"

ensure_api() {
  local api="$1"
  if grep -qx "$api" <<<"$enabled_apis"; then
    report_exists "api $api"
  else
    gcloud services enable "$api" --project="$PROJECT_ID" --quiet
    enabled_apis+=$'\n'"$api"
    report_created "api $api"
  fi
}

# 1a. Verify billing budget exists before creating any billable resources.
billing_account_name="$(gcloud billing projects describe "$PROJECT_ID" --format='value(billingAccountName)')"
if [[ -z "$billing_account_name" ]]; then
  echo "ERROR: project $PROJECT_ID is not linked to a billing account" >&2
  exit 1
fi
billing_account="${billing_account_name#billingAccounts/}"

ensure_api "billingbudgets.googleapis.com"

budgets_json=""
for attempt in 1 2 3 4 5; do
  if budgets_json="$(gcloud billing budgets list --billing-account="$billing_account" --format=json 2>/dev/null)"; then
    break
  fi
  if [[ "$attempt" -eq 5 ]]; then
    budgets_json="$(gcloud billing budgets list --billing-account="$billing_account" --format=json)"
  fi
  sleep 3
done
if ! jq -e '
  any(.[];
    ((.displayName // "") | ascii_downcase | contains("routerewind")) or
    ((.amount.specifiedAmount.currencyCode // "") == "USD" and ((.amount.specifiedAmount.units // "" | tostring) == "5"))
  )
' <<<"$budgets_json" >/dev/null; then
  echo "ERROR: no 5 USD or 'routerewind' budget found on billing account $billing_account. Create it in Cloud Billing before running bootstrap." >&2
  exit 1
fi
echo "budget: ok ($billing_account)"

# 1b. Enable required APIs.
apis=(
  run.googleapis.com
  storage.googleapis.com
  artifactregistry.googleapis.com
  secretmanager.googleapis.com
  cloudscheduler.googleapis.com
  iam.googleapis.com
  iamcredentials.googleapis.com
  monitoring.googleapis.com
)
for api in "${apis[@]}"; do
  ensure_api "$api"
done

# 1c. Cloud Storage bucket, object versioning and lifecycle rule.
if gcloud storage buckets describe "gs://${BUCKET}" --project="$PROJECT_ID" >/dev/null 2>&1; then
  report_exists "bucket gs://${BUCKET}"
else
  gcloud storage buckets create "gs://${BUCKET}" \
    --project="$PROJECT_ID" \
    --location="$REGION" \
    --default-storage-class=STANDARD \
    --uniform-bucket-level-access \
    --public-access-prevention \
    --quiet
  report_created "bucket gs://${BUCKET}"
fi

tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

# Object versioning: overwriting or deleting an object keeps the old bytes
# as a non-current version, which the lifecycle rule below then removes.
bucket_desc="$(gcloud storage buckets describe "gs://${BUCKET}" --project="$PROJECT_ID" --format=json)"
if jq -e '(.versioning_enabled // .versioning.enabled // false) == true' <<<"$bucket_desc" >/dev/null; then
  report_exists "bucket-versioning gs://${BUCKET}"
else
  gcloud storage buckets update "gs://${BUCKET}" \
    --project="$PROJECT_ID" \
    --versioning \
    --quiet >/dev/null
  report_created "bucket-versioning gs://${BUCKET}"
fi

# Lifecycle: delete only NON-CURRENT versions under the prod prefixes, 2 days
# after they stopped being current. The live object never matches
# (isLive: false). The old rule (age: 2) also matched the live serving
# segment and deleted it on 2026-12-05, which broke the next deploy.
lifecycle_file="${tmp_dir}/lifecycle.json"
cat >"$lifecycle_file" <<'EOF'
{
  "rule": [
    {
      "action": {"type": "Delete"},
      "condition": {
        "isLive": false,
        "daysSinceNoncurrentTime": 2,
        "matchesPrefix": ["segments/prod/", "state/prod/"]
      }
    }
  ]
}
EOF

if jq -e '
  ((.lifecycle_config.rule // .lifecycle.rule // []) | length == 1) and
  any((.lifecycle_config.rule // .lifecycle.rule // [])[];
    (.action.type // "") == "Delete" and
    ((.condition | if has("isLive") then .isLive else .is_live end) == false) and
    ((.condition.daysSinceNoncurrentTime // .condition.days_since_noncurrent_time // 0) == 2) and
    (.condition.age == null) and
    ((.condition.matchesPrefix // .condition.matches_prefix // []) | sort) == ["segments/prod/", "state/prod/"]
  )
' <<<"$bucket_desc" >/dev/null; then
  report_exists "bucket-lifecycle gs://${BUCKET} (non-current versions only)"
else
  gcloud storage buckets update "gs://${BUCKET}" \
    --project="$PROJECT_ID" \
    --lifecycle-file="$lifecycle_file" \
    --quiet >/dev/null
  report_created "bucket-lifecycle gs://${BUCKET} (non-current versions only)"
fi

# 1d. Artifact Registry docker repository `rr` with 5-version cleanup policy.
if gcloud artifacts repositories describe rr --location="$REGION" --project="$PROJECT_ID" >/dev/null 2>&1; then
  report_exists "artifact-registry rr"
else
  gcloud artifacts repositories create rr \
    --repository-format=docker \
    --location="$REGION" \
    --project="$PROJECT_ID" \
    --description="RouteRewind container images" \
    --quiet
  report_created "artifact-registry rr"
fi

cleanup_policy_file="${tmp_dir}/ar-cleanup.json"
cat >"$cleanup_policy_file" <<'EOF'
[
  {
    "name": "keep-5-most-recent",
    "action": {"type": "Keep"},
    "mostRecentVersions": {"keepCount": 5}
  },
  {
    "name": "delete-older",
    "action": {"type": "Delete"},
    "condition": {"tagState": "ANY", "olderThan": "3600s"}
  }
]
EOF

ar_desc="$(gcloud artifacts repositories describe rr --location="$REGION" --project="$PROJECT_ID" --format=json 2>/dev/null)"
if jq -e '
  (.cleanupPolicies // {}) as $p |
  ((.cleanupPolicyDryRun // false) == false) and
  ($p["keep-5-most-recent"] != null) and
  (($p["keep-5-most-recent"].mostRecentVersions.keepCount // 0) == 5) and
  ($p["delete-older"] != null)
' <<<"$ar_desc" >/dev/null; then
  report_exists "artifact-registry-cleanup rr"
else
  gcloud artifacts repositories set-cleanup-policies rr \
    --location="$REGION" \
    --project="$PROJECT_ID" \
    --policy="$cleanup_policy_file" \
    --no-dry-run \
    --quiet >/dev/null
  report_created "artifact-registry-cleanup rr"
fi

# 1f (created before 1e IAM bindings so rr-server can bind to the secret).
if gcloud secrets describe rr-admin-token --project="$PROJECT_ID" >/dev/null 2>&1; then
  report_exists "secret rr-admin-token"
else
  gcloud secrets create rr-admin-token \
    --replication-policy=automatic \
    --project="$PROJECT_ID" \
    --quiet
  report_created "secret rr-admin-token"
fi

secret_versions="$(gcloud secrets versions list rr-admin-token --project="$PROJECT_ID" --format='value(name)')"
if [[ -n "$secret_versions" ]]; then
  report_exists "secret-version rr-admin-token"
else
  # Generate random token directly into Secret Manager without storing or echoing.
  head -c 32 /dev/urandom | xxd -p -c 64 | tr -d '\n' | \
    gcloud secrets versions add rr-admin-token --project="$PROJECT_ID" --data-file=- --quiet >/dev/null
  report_created "secret-version rr-admin-token"
fi

# 1e. Service accounts and least-privilege IAM bindings.
# Note: GCP requires service account IDs to be 6-30 characters, so rr-k6 and
# rr-ci from blueprint §11 are named rr-k6-load and rr-ci-cd.
service_accounts=(rr-server rr-ingest rr-scheduler rr-k6-load rr-ci-cd)
for sa in "${service_accounts[@]}"; do
  sa_email="${sa}@${PROJECT_ID}.iam.gserviceaccount.com"
  if gcloud iam service-accounts describe "$sa_email" --project="$PROJECT_ID" >/dev/null 2>&1; then
    report_exists "service-account ${sa}"
  else
    gcloud iam service-accounts create "$sa" \
      --display-name="$sa" \
      --project="$PROJECT_ID" \
      --quiet
    report_created "service-account ${sa}"
  fi
done

ensure_bucket_iam() {
  local member="$1"
  local role="$2"
  local cond_title="${3:-}"
  local cond_expr="${4:-}"
  local policy
  policy="$(gcloud storage buckets get-iam-policy "gs://${BUCKET}" --project="$PROJECT_ID" --format=json)"

  if [[ -z "$cond_expr" ]]; then
    if jq -e --arg m "$member" --arg r "$role" '
      any(.bindings[]?; .role == $r and (.condition == null) and ((.members // []) | index($m) != null))
    ' <<<"$policy" >/dev/null; then
      report_exists "iam-bucket ${member} ${role}"
    else
      retry_iam gcloud storage buckets add-iam-policy-binding "gs://${BUCKET}" \
        --project="$PROJECT_ID" \
        --member="$member" \
        --role="$role" \
        --condition=None \
        --quiet >/dev/null
      report_created "iam-bucket ${member} ${role}"
    fi
  else
    if jq -e --arg m "$member" --arg r "$role" --arg e "$cond_expr" '
      any(.bindings[]?; .role == $r and (.condition.expression // "") == $e and ((.members // []) | index($m) != null))
    ' <<<"$policy" >/dev/null; then
      report_exists "iam-bucket ${member} ${role} (${cond_title})"
    else
      retry_iam gcloud storage buckets add-iam-policy-binding "gs://${BUCKET}" \
        --project="$PROJECT_ID" \
        --member="$member" \
        --role="$role" \
        --condition="title=${cond_title},expression=${cond_expr}" \
        --quiet >/dev/null
      report_created "iam-bucket ${member} ${role} (${cond_title})"
    fi
  fi
}

ensure_secret_iam() {
  local secret="$1"
  local member="$2"
  local role="$3"
  local policy
  policy="$(gcloud secrets get-iam-policy "$secret" --project="$PROJECT_ID" --format=json)"
  if jq -e --arg m "$member" --arg r "$role" '
    any(.bindings[]?; .role == $r and (.condition == null) and ((.members // []) | index($m) != null))
  ' <<<"$policy" >/dev/null; then
    report_exists "iam-secret ${secret} ${member} ${role}"
  else
    retry_iam gcloud secrets add-iam-policy-binding "$secret" \
      --project="$PROJECT_ID" \
      --member="$member" \
      --role="$role" \
      --condition=None \
      --quiet >/dev/null
    report_created "iam-secret ${secret} ${member} ${role}"
  fi
}

ensure_project_iam() {
  local member="$1"
  local role="$2"
  local policy
  policy="$(gcloud projects get-iam-policy "$PROJECT_ID" --format=json)"
  if jq -e --arg m "$member" --arg r "$role" '
    any(.bindings[]?; .role == $r and (.condition == null) and ((.members // []) | index($m) != null))
  ' <<<"$policy" >/dev/null; then
    report_exists "iam-project ${member} ${role}"
  else
    retry_iam gcloud projects add-iam-policy-binding "$PROJECT_ID" \
      --member="$member" \
      --role="$role" \
      --condition=None \
      --quiet >/dev/null
    report_created "iam-project ${member} ${role}"
  fi
}

ensure_sa_iam() {
  local target_sa="$1"
  local member="$2"
  local role="$3"
  local policy
  policy="$(gcloud iam service-accounts get-iam-policy "$target_sa" --project="$PROJECT_ID" --format=json)"
  if jq -e --arg m "$member" --arg r "$role" '
    any(.bindings[]?; .role == $r and (.condition == null) and ((.members // []) | index($m) != null))
  ' <<<"$policy" >/dev/null; then
    report_exists "iam-sa ${target_sa} ${member} ${role}"
  else
    retry_iam gcloud iam service-accounts add-iam-policy-binding "$target_sa" \
      --project="$PROJECT_ID" \
      --member="$member" \
      --role="$role" \
      --condition=None \
      --quiet >/dev/null
    report_created "iam-sa ${target_sa} ${member} ${role}"
  fi
}

sa_server="rr-server@${PROJECT_ID}.iam.gserviceaccount.com"
sa_ingest="rr-ingest@${PROJECT_ID}.iam.gserviceaccount.com"
sa_k6="rr-k6-load@${PROJECT_ID}.iam.gserviceaccount.com"
sa_ci="rr-ci-cd@${PROJECT_ID}.iam.gserviceaccount.com"

ensure_bucket_iam "serviceAccount:${sa_server}" "roles/storage.objectViewer"
ensure_secret_iam "rr-admin-token" "serviceAccount:${sa_server}" "roles/secretmanager.secretAccessor"
ensure_bucket_iam "serviceAccount:${sa_ingest}" "roles/storage.objectUser"
ensure_bucket_iam "serviceAccount:${sa_k6}" "roles/storage.objectCreator" \
  "results-prefix-only" \
  "resource.name.startsWith(\"projects/_/buckets/${BUCKET}/objects/results/\")"
# The load test's swapper and scraper send the admin token.
ensure_secret_iam "rr-admin-token" "serviceAccount:${sa_k6}" "roles/secretmanager.secretAccessor"
ensure_project_iam "serviceAccount:${sa_ci}" "roles/run.developer"
ensure_project_iam "serviceAccount:${sa_ci}" "roles/artifactregistry.writer"
ensure_sa_iam "$sa_server" "serviceAccount:${sa_ci}" "roles/iam.serviceAccountUser"
ensure_sa_iam "$sa_ingest" "serviceAccount:${sa_ci}" "roles/iam.serviceAccountUser"
ensure_sa_iam "$sa_k6" "serviceAccount:${sa_ci}" "roles/iam.serviceAccountUser"

# 1g. Workload Identity Federation pool & OIDC provider for GitHub Actions.
if gcloud iam workload-identity-pools describe github --location=global --project="$PROJECT_ID" >/dev/null 2>&1; then
  report_exists "wif-pool github"
else
  gcloud iam workload-identity-pools create github \
    --location=global \
    --display-name="GitHub Actions" \
    --project="$PROJECT_ID" \
    --quiet
  report_created "wif-pool github"
fi

if gcloud iam workload-identity-pools providers describe github \
  --location=global --workload-identity-pool=github --project="$PROJECT_ID" >/dev/null 2>&1; then
  report_exists "wif-provider github"
else
  gcloud iam workload-identity-pools providers create-oidc github \
    --location=global \
    --workload-identity-pool=github \
    --display-name="GitHub OIDC" \
    --issuer-uri="https://token.actions.githubusercontent.com" \
    --attribute-mapping="google.subject=assertion.sub,attribute.repository=assertion.repository" \
    --attribute-condition="assertion.repository == '${GITHUB_REPO}'" \
    --project="$PROJECT_ID" \
    --quiet
  report_created "wif-provider github"
fi

project_number="$(gcloud projects describe "$PROJECT_ID" --format='value(projectNumber)')"
wif_principal="principalSet://iam.googleapis.com/projects/${project_number}/locations/global/workloadIdentityPools/github/attribute.repository/${GITHUB_REPO}"
ensure_sa_iam "$sa_ci" "$wif_principal" "roles/iam.workloadIdentityUser"

provider_resource="$(gcloud iam workload-identity-pools providers describe github \
  --location=global --workload-identity-pool=github --project="$PROJECT_ID" --format='value(name)')"

# 1h. Cloud Monitoring dashboard.
dashboard_name="$(jq -r '.displayName' scripts/dashboard.json)"
dashboards_json="$(gcloud monitoring dashboards list --project="$PROJECT_ID" --format=json)"
if jq -e --arg n "$dashboard_name" 'any(.[]; .displayName == $n)' <<<"$dashboards_json" >/dev/null; then
  report_exists "dashboard ${dashboard_name}"
else
  gcloud monitoring dashboards create \
    --project="$PROJECT_ID" \
    --config-from-file=scripts/dashboard.json \
    --quiet >/dev/null
  report_created "dashboard ${dashboard_name}"
fi

printf 'WIF_PROVIDER=%s\n' "$provider_resource"
printf 'CI_SERVICE_ACCOUNT=%s\n' "$sa_ci"
printf '%d created\n' "$created"
