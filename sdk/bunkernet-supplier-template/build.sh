#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TARGET="riscv64imac-unknown-none-elf"
LINKER="$SCRIPT_DIR/linker.ld"
OUT_DIR="$SCRIPT_DIR/build"
OUT_BIN="$OUT_DIR/abc.bin"
RUSTFLAGS_BASE="-C target-feature=+m,-a,-c,-zca,-f,-d -C link-arg=-T${LINKER} --remap-path-prefix=${SCRIPT_DIR}=sdk/bunkernet-supplier-template"

SYSROOT="$(rustc --print sysroot 2>/dev/null || true)"
if ! rustc --version 2>/dev/null | grep -q "nightly"; then
  echo "error: a nightly rustc toolchain is required for -Z build-std=core (tested with nightly-2026-03-18)" >&2
  exit 1
fi

OBJCOPY="$(find "$SYSROOT" -name llvm-objcopy 2>/dev/null | head -n 1 || true)"
if [[ -z "$OBJCOPY" ]]; then
  OBJCOPY="$(find "${RUSTUP_HOME:-$HOME/.rustup}" -name llvm-objcopy 2>/dev/null | head -n 1 || true)"
fi
if [[ -z "$OBJCOPY" ]]; then
  OBJCOPY="$(command -v rust-objcopy || command -v llvm-objcopy || true)"
fi
if [[ -z "$OBJCOPY" ]]; then
  echo "error: llvm-objcopy / rust-objcopy not found (run: rustup component add llvm-tools)" >&2
  exit 1
fi

READELF="$(find "$SYSROOT" -name llvm-readelf 2>/dev/null | head -n 1 || true)"
if [[ -z "$READELF" ]]; then
  READELF="$(find "${RUSTUP_HOME:-$HOME/.rustup}" -name llvm-readelf 2>/dev/null | head -n 1 || true)"
fi
if [[ -z "$READELF" ]]; then
  READELF="$(command -v rust-readelf || command -v llvm-readelf || command -v readelf || true)"
fi

mkdir -p "$OUT_DIR"

pushd "$SCRIPT_DIR" >/dev/null
RUSTFLAGS="$RUSTFLAGS_BASE" cargo build --release --target "$TARGET" -Z build-std=core
ELF="target/$TARGET/release/bunkernet-supplier-abc"

if [[ -n "$READELF" ]]; then
  if "$READELF" -S -W "$ELF" 2>/dev/null | awk '
    /^ *\[ *[0-9]+\]/ {
      sub(/^ *\[ *[0-9]+\] */, "")
      name = $1; size = $5; flags = $7
      if ((name ~ /^\.(data|sdata|bss|sbss)(\.|$)/ || flags ~ /W/) && size ~ /[1-9a-fA-F]/) {
        bad = 1
      }
    }
    END { exit bad ? 1 : 0 }
  '; then
    :
  else
    echo "error: $ELF contains non-empty writable global sections (.data/.sdata/.bss/.sbss); stateless RV64IM verifiers must use stack-only state" >&2
    exit 1
  fi
fi

"$OBJCOPY" -O binary "$ELF" "$OUT_BIN"
popd >/dev/null

SIZE=$(wc -c < "$OUT_BIN" | tr -d ' ')
REM=$(( SIZE % 4 ))
if (( REM != 0 )); then
  PAD=$(( 4 - REM ))
  dd if=/dev/zero bs=1 count="$PAD" >> "$OUT_BIN" 2>/dev/null
  SIZE=$(( SIZE + PAD ))
fi

if (( SIZE == 0 || SIZE > 131072 || SIZE % 4 != 0 )); then
  echo "error: $OUT_BIN invalid RV64IM module size: $SIZE bytes (must be 4..131072 and 4-byte aligned)" >&2
  exit 1
fi

echo "Built RV64IM module: $OUT_BIN ($SIZE bytes)"
