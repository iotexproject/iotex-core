#!/usr/bin/env bash
set -euo pipefail

# Idempotent installer/updater for the IoTeX BunkerNet v2 stack on Ubuntu 24.04 x86_64.
# Usage: sudo ./deploy/bunkernet/install.sh

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
BIN_DEST="/usr/local/bin/bunkernet-stack"
UNIT_DEST="/etc/systemd/system/bunkernet-stack.service"
DATA_DIR="${BUNKERNET_DATA_DIR:-/var/lib/bunkernet}"
ENV_DIR="/etc/bunkernet"

export PATH="${PATH}:/usr/local/go/bin"

if [[ "$(id -u)" -ne 0 ]]; then
  echo "error: please run as root (e.g. sudo $0)" >&2
  exit 1
fi

if ! command -v go >/dev/null 2>&1; then
  echo "error: go not found in PATH (/usr/local/go/bin). Install Go 1.24+ first." >&2
  exit 1
fi

echo "[1/5] Ensuring bunkernet user and directories..."
if ! id -u bunkernet >/dev/null 2>&1; then
  useradd --system --home-dir "${DATA_DIR}" --shell /usr/sbin/nologin bunkernet
fi
mkdir -p "${DATA_DIR}" "${ENV_DIR}"
chown -R bunkernet:bunkernet "${DATA_DIR}"
chmod 0750 "${DATA_DIR}"

echo "[2/5] Building bunkernet-stack from ${REPO_ROOT} ($(go version))..."
TMP_BIN="${BIN_DEST}.new.$$"
(
  cd "${REPO_ROOT}"
  CGO_ENABLED=1 go build -tags nosilkworm -trimpath -o "${TMP_BIN}" ./tools/bunkernet-stack
)
chmod 0755 "${TMP_BIN}"

echo "[3/5] Installing systemd unit ${UNIT_DEST}..."
install -m 0644 "${SCRIPT_DIR}/bunkernet-stack.service" "${UNIT_DEST}"
systemctl daemon-reload
systemctl enable bunkernet-stack.service

echo "[4/5] Atomic binary swap & service restart..."
if systemctl is-active --quiet bunkernet-stack.service; then
  systemctl stop bunkernet-stack.service
fi
mv -f "${TMP_BIN}" "${BIN_DEST}"
systemctl start bunkernet-stack.service

echo "[5/5] Waiting for local health endpoint..."
for i in $(seq 1 30); do
  if curl -fsS http://127.0.0.1:8080/api/health >/dev/null 2>&1; then
    echo "bunkernet-stack is UP:"
    curl -s http://127.0.0.1:8080/api/health
    echo
    exit 0
  fi
  sleep 2
done

echo "warning: service started but /api/health did not respond within 60s; check logs:"
journalctl -u bunkernet-stack.service -n 50 --no-pager
exit 1
