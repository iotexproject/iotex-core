#!/usr/bin/env bash
# Tears down the 24-validator GCP cluster (pqai-val-00..23) and firewall rule.
set -euo pipefail

PROJECT_ID="${GCP_PROJECT_ID:-$(gcloud config get-value project 2>/dev/null || true)}"
ZONES_STR="${GCP_ZONES:-us-central1-a us-central1-b us-central1-c us-central1-f}"
FIREWALL_RULE="pqai-val-internal-mesh"

if [[ -z "${PROJECT_ID}" ]]; then
  echo "error: set GCP_PROJECT_ID or configure gcloud default project" >&2
  exit 1
fi

read -r -a ZONES <<< "${ZONES_STR}"
NUM_ZONES=${#ZONES[@]}

echo "==> Deleting 24 validator VMs (pqai-val-00..23)..."
for i in $(seq 0 23); do
  name=$(printf "pqai-val-%02d" "${i}")
  zone="${ZONES[$((i % NUM_ZONES))]}"
  if gcloud compute instances describe "${name}" --project="${PROJECT_ID}" --zone="${zone}" >/dev/null 2>&1; then
    gcloud compute instances delete "${name}" \
      --project="${PROJECT_ID}" \
      --zone="${zone}" \
      --quiet &
  fi
done
wait

echo "==> Deleting firewall rule ${FIREWALL_RULE}..."
if gcloud compute firewall-rules describe "${FIREWALL_RULE}" --project="${PROJECT_ID}" >/dev/null 2>&1; then
  gcloud compute firewall-rules delete "${FIREWALL_RULE}" --project="${PROJECT_ID}" --quiet
fi

echo "==> GCP 24-node cluster teardown complete."
