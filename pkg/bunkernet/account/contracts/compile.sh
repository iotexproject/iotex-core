#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
OUT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)/artifacts"
SOLC="${SOLC:-solc}"

mkdir -p "$OUT_DIR"
"$SOLC" \
  --optimize \
  --optimize-runs 200 \
  --evm-version shanghai \
  --overwrite \
  --abi \
  --bin \
  --bin-runtime \
  -o "$OUT_DIR" \
  "$SCRIPT_DIR/PluggableCipherAccount.sol"
