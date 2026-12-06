#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TESTDATA_DIR="$(dirname "$SCRIPT_DIR")/testdata"
TARGET="riscv64imac-unknown-none-elf"
LINKER="$SCRIPT_DIR/linker.ld"
RUSTFLAGS_BASE="-C target-feature=+m,-a,-c,-zca,-f,-d -C link-arg=-T${LINKER}"

OBJCOPY="$(find "${RUSTUP_HOME:-$HOME/.rustup}" -name llvm-objcopy 2>/dev/null | head -n 1 || true)"
if [[ -z "$OBJCOPY" ]]; then
  OBJCOPY="$(command -v rust-objcopy || command -v llvm-objcopy || true)"
fi
if [[ -z "$OBJCOPY" ]]; then
  echo "error: llvm-objcopy / rust-objcopy not found (install llvm-tools via rustup component add llvm-tools)" >&2
  exit 1
fi

mkdir -p "$TESTDATA_DIR"

for crate in \
  wots_sha256 \
  toy_lattice \
  canary_hash \
  ml_dsa_44 \
  xmss_10_192 \
  lamport_ots_256 \
  canary_rung1_trunc24 \
  canary_rung2_tiny_lwe \
  canary_rung3_affine_leak; do
  echo "Building $crate for pure RV64IM..."
  pushd "$SCRIPT_DIR/$crate" >/dev/null
  RUSTFLAGS="$RUSTFLAGS_BASE" cargo build --release --target "$TARGET" -Z build-std=core
  ELF="target/$TARGET/release/$crate"
  OUT="$TESTDATA_DIR/$crate.bin"
  "$OBJCOPY" -O binary "$ELF" "$OUT"
  SIZE=$(wc -c < "$OUT" | tr -d ' ')
  REM=$(( SIZE % 4 ))
  if (( REM != 0 )); then
    PAD=$(( 4 - REM ))
    dd if=/dev/zero bs=1 count="$PAD" >> "$OUT" 2>/dev/null
    SIZE=$(( SIZE + PAD ))
  fi
  if (( SIZE == 0 || SIZE > 131072 || SIZE % 4 != 0 )); then
    echo "error: $OUT invalid RV64IM module size: $SIZE" >&2
    exit 1
  fi
  echo "  -> $OUT ($SIZE bytes)"
  popd >/dev/null
done
