#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
OUT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)/artifacts"
SOLC="${SOLC:-solc}"

# Pinned compiler settings for reproducible PluggableCipherAccount / CipherAccountFactory builds
# Reference compiler: solc 0.8.34+commit.80d5c536 (--optimize-runs 200 --evm-version shanghai)
mkdir -p "$OUT_DIR"
"$SOLC" \
  --base-path "$SCRIPT_DIR" \
  --metadata-hash none \
  --optimize \
  --optimize-runs 200 \
  --evm-version shanghai \
  --overwrite \
  --abi \
  --bin \
  --bin-runtime \
  -o "$OUT_DIR" \
  "$SCRIPT_DIR/PluggableCipherAccount.sol"
rm -f "$OUT_DIR"/ICipherRegistry.*
