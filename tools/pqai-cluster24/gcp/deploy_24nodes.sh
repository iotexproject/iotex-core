#!/usr/bin/env bash
# Turnkey 24-validator IoTeX IIP-66 cluster deployer for Google Cloud Compute Engine.
# Provisions 24 VMs (pqai-val-00..23), creates internal VPC firewall rules for P2P & gRPC,
# distributes iotex-server/ioctl binaries + systemd units, and runs pqai-cluster24 in --hosts-file mode.
set -euo pipefail

PROJECT_ID="${GCP_PROJECT_ID:-$(gcloud config get-value project 2>/dev/null || true)}"
REGION="${GCP_REGION:-us-central1}"
ZONES_STR="${GCP_ZONES:-us-central1-a us-central1-b us-central1-c us-central1-f}"
MACHINE_TYPE="${GCP_MACHINE_TYPE:-e2-standard-2}"
IMAGE_FAMILY="${GCP_IMAGE_FAMILY:-ubuntu-2404-lts-amd64}"
IMAGE_PROJECT="${GCP_IMAGE_PROJECT:-ubuntu-os-cloud}"
NETWORK="${GCP_NETWORK:-default}"
TAG="pqai-val"
FIREWALL_RULE="pqai-val-internal-mesh"
WORK_DIR="${WORK_DIR:-$(pwd)/.gcp-cluster24}"
TARGET_ARCH="${TARGET_ARCH:-amd64}"
SSH_KEY="${GCP_SSH_KEY:-${HOME}/.ssh/google_compute_engine}"
P2P_PORT="${P2P_PORT:-34000}"
GRPC_PORT="${GRPC_PORT:-35000}"
WEB3_PORT="${WEB3_PORT:-36000}"

if [[ -z "${PROJECT_ID}" ]]; then
  echo "error: set GCP_PROJECT_ID or configure gcloud default project" >&2
  exit 1
fi

read -r -a ZONES <<< "${ZONES_STR}"
NUM_ZONES=${#ZONES[@]}
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"

mkdir -p "${WORK_DIR}/bin"
chmod 700 "${WORK_DIR}"

echo "==> Building binaries from ${REPO_ROOT}..."
GOOS=linux GOARCH="${TARGET_ARCH}" go build -C "${REPO_ROOT}" -o "${WORK_DIR}/bin/iotex-server" ./server
go build -C "${REPO_ROOT}" -o "${WORK_DIR}/bin/ioctl" ./tools/ioctl
go build -C "${REPO_ROOT}" -o "${WORK_DIR}/bin/pqai-cluster24" ./tools/pqai-cluster24

echo "==> Ensuring internal VPC firewall rule ${FIREWALL_RULE}..."
if ! gcloud compute firewall-rules describe "${FIREWALL_RULE}" --project="${PROJECT_ID}" >/dev/null 2>&1; then
  gcloud compute firewall-rules create "${FIREWALL_RULE}" \
    --project="${PROJECT_ID}" \
    --network="${NETWORK}" \
    --allow="tcp:${P2P_PORT},tcp:${GRPC_PORT},tcp:${WEB3_PORT}" \
    --source-tags="${TAG}" \
    --target-tags="${TAG}" \
    --description="Allow IoTeX 24-node P2P (X25519MLKEM768+SLH-DSA), gRPC, and Web3 traffic"
fi

echo "==> Creating 24 validator VMs (pqai-val-00..23, ${MACHINE_TYPE}) across ${NUM_ZONES} zones..."
CREATE_PIDS=()
for i in $(seq 0 23); do
  name=$(printf "pqai-val-%02d" "${i}")
  zone="${ZONES[$((i % NUM_ZONES))]}"
  if ! gcloud compute instances describe "${name}" --project="${PROJECT_ID}" --zone="${zone}" >/dev/null 2>&1; then
    gcloud compute instances create "${name}" \
      --project="${PROJECT_ID}" \
      --zone="${zone}" \
      --machine-type="${MACHINE_TYPE}" \
      --image-family="${IMAGE_FAMILY}" \
      --image-project="${IMAGE_PROJECT}" \
      --boot-disk-size=50GB \
      --network="${NETWORK}" \
      --tags="${TAG}" \
      --quiet &
    CREATE_PIDS+=($!)
  fi
done
for pid in ${CREATE_PIDS[@]+"${CREATE_PIDS[@]}"}; do
  wait "${pid}"
done

echo "==> Waiting for SSH readiness and collecting internal/external IPs + host keys..."
HOSTS_JSON="${WORK_DIR}/hosts.json"
KNOWN_HOSTS="${WORK_DIR}/known_hosts"
: > "${KNOWN_HOSTS}"
chmod 600 "${KNOWN_HOSTS}"
echo "[" > "${HOSTS_JSON}"
for i in $(seq 0 23); do
  name=$(printf "pqai-val-%02d" "${i}")
  zone="${ZONES[$((i % NUM_ZONES))]}"
  int_ip=$(gcloud compute instances describe "${name}" --project="${PROJECT_ID}" --zone="${zone}" \
    --format="value(networkInterfaces[0].networkIP)")
  ext_ip=$(gcloud compute instances describe "${name}" --project="${PROJECT_ID}" --zone="${zone}" \
    --format="value(networkInterfaces[0].accessConfigs[0].natIP)")

  until gcloud compute ssh "${name}" --project="${PROJECT_ID}" --zone="${zone}" --command="true" --quiet >/dev/null 2>&1; do
    sleep 2
  done

  # Fetch SSH host public keys over the authenticated gcloud compute ssh channel.
  host_keys=$(gcloud compute ssh "${name}" --project="${PROJECT_ID}" --zone="${zone}" --quiet \
    --command="cat /etc/ssh/ssh_host_*_key.pub 2>/dev/null || true")
  if [[ -z "${host_keys}" ]]; then
    echo "error: failed to retrieve SSH host public keys from ${name}" >&2
    exit 1
  fi
  while IFS= read -r kline; do
    if [[ -n "${kline}" ]]; then
      printf '%s %s\n' "${ext_ip}" "${kline}" >> "${KNOWN_HOSTS}"
    fi
  done <<< "${host_keys}"

  comma=","
  if [[ "${i}" -eq 23 ]]; then
    comma=""
  fi
  ssh_key_block=""
  if [[ -f "${SSH_KEY}" ]]; then
    ssh_key_block=$(printf '    "sshKey": "%s",\n' "${SSH_KEY}")
  fi
  cat >> "${HOSTS_JSON}" <<EOF
  {
    "index": ${i},
    "host": "${int_ip}",
    "p2pPort": ${P2P_PORT},
    "grpcPort": ${GRPC_PORT},
    "web3Port": ${WEB3_PORT},
    "sshUser": "${USER}",
    "sshHost": "${ext_ip}",
${ssh_key_block}    "configPath": "/opt/iotex/config.yaml",
    "dataDir": "/opt/iotex/data"
  }${comma}
EOF
done
echo "]" >> "${HOSTS_JSON}"
chmod 600 "${HOSTS_JSON}" "${KNOWN_HOSTS}"

echo "==> Distributing iotex-server binary & systemd unit to all 24 VMs..."
DIST_PIDS=()
for i in $(seq 0 23); do
  name=$(printf "pqai-val-%02d" "${i}")
  zone="${ZONES[$((i % NUM_ZONES))]}"
  (
    gcloud compute ssh "${name}" --project="${PROJECT_ID}" --zone="${zone}" --quiet \
      --command="sudo mkdir -p /opt/iotex/data && sudo chown -R \$USER:\$USER /opt/iotex && sudo chmod 700 /opt/iotex /opt/iotex/data"
    gcloud compute scp --project="${PROJECT_ID}" --zone="${zone}" --quiet \
      "${WORK_DIR}/bin/iotex-server" "${name}:/opt/iotex/iotex-server"
    gcloud compute ssh "${name}" --project="${PROJECT_ID}" --zone="${zone}" --quiet --command="sudo tee /etc/systemd/system/iotex-server.service >/dev/null <<'UNIT'
[Unit]
Description=IoTeX IIP-66 Validator Node
After=network-online.target

[Service]
Type=simple
ExecStart=/opt/iotex/iotex-server -genesis-path=/opt/iotex/genesis.yaml -config-path=/opt/iotex/config.yaml -plugin=gateway
Restart=no
LimitNOFILE=65535

[Install]
WantedBy=multi-user.target
UNIT
sudo systemctl daemon-reload"
  ) &
  DIST_PIDS+=($!)
done
for pid in ${DIST_PIDS[@]+"${DIST_PIDS[@]}"}; do
  wait "${pid}"
done

echo "==> Provisioning complete. Hosts manifest written to ${HOSTS_JSON}; known_hosts written to ${KNOWN_HOSTS}."
echo "    To distribute configs/keys, start all 24 remote services, and run stress verification from a VPC-reachable runner:"
echo "    ${WORK_DIR}/bin/pqai-cluster24 --hosts-file ${HOSTS_JSON} --ssh-known-hosts ${KNOWN_HOSTS} --ioctl-bin ${WORK_DIR}/bin/ioctl --work-dir ${WORK_DIR}/run"
